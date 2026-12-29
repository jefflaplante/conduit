package gateway

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"time"

	"conduit/internal/brain/rem"
	"conduit/internal/housekeeping"
	"conduit/internal/maintenance"
	"conduit/internal/members"
	"conduit/internal/principal"
)

// The nightly REM cycle on members' own brains. It runs after the owner's,
// one member after the other, each on their own open Brain under their
// write lock, and reads nothing else: no daily log, no recall log, no other
// database. No model is asked. What the run reports is counts.

// memberREMPhases is the owner's list with pruning first: a member's facts
// have a hard cap, so room is made before anything is added.
var memberREMPhases = []string{"triage", "pruning", "reflect", "consolidation", "integration", "grooming"}

// memberREMRoomPercent is how full a member's long-term memory may be
// before a night archives what they no longer use, and how full the cycle
// itself may make it. The rest stays free for what they ask to keep.
const memberREMRoomPercent = 90

// memberREMPoll is how often a waiting run looks whether the live turns
// are over (a var for tests).
var memberREMPoll = 2 * time.Second

// membersREM is what a night did for all members together.
type membersREM struct {
	cleaned, failed, left                                                 int
	promoted, merged, archived, expired, cold, relationships, reflections int
	dryRun                                                                bool
}

// addTo folds the counts into the rem_cycle task's result. With no member
// to clean the result is the owner's, unchanged.
func (m membersREM) addTo(res *housekeeping.Result) {
	if m.cleaned+m.failed+m.left == 0 {
		return
	}
	counts, _ := res.Details.(map[string]int)
	if counts == nil {
		counts = map[string]int{}
	}
	counts["member_brains"], counts["member_brains_failed"], counts["member_brains_left"] = m.cleaned, m.failed, m.left
	counts["member_promoted"], counts["member_merged"] = m.promoted, m.merged
	counts["member_archived"], counts["member_expired_deleted"], counts["member_cold_evicted"] = m.archived, m.expired, m.cold
	counts["member_relationships_created"], counts["member_reflections_groomed"] = m.relationships, m.reflections
	res.Details = counts
	res.Summary += fmt.Sprintf("; members: %d brain(s) done, %d failed, %d left for the next night", m.cleaned, m.failed, m.left)
	if m.failed > 0 {
		res.Warnings = append(res.Warnings, fmt.Sprintf("REM failed on %d member brain(s)", m.failed))
	}
	if !m.dryRun {
		res.Removed += m.expired + m.cold
	}
}

// runMembersREM runs the cycle for every member with memory on, the one
// whose last cycle is longest ago first. Between two members it waits for
// live turns to end. A run that started inside the night window stops when
// the window closes; the members left are first the next night.
func (g *Gateway) runMembersREM(ctx context.Context, dryRun bool) membersREM {
	out := membersREM{dryRun: dryRun}
	s := g.memberStores
	if s == nil || s.reg == nil || s.brainCfg == nil {
		return out
	}
	var todo []members.Member
	for _, m := range s.reg.Active() {
		if m.MemoryOn() && s.brainExists(m.ID) {
			todo = append(todo, m)
		}
	}
	g.memberREMMu.Lock()
	defer g.memberREMMu.Unlock()
	sort.SliceStable(todo, func(i, j int) bool { return g.memberREMLast[todo[i].ID].Before(g.memberREMLast[todo[j].ID]) })
	closed := g.nightWindowClosed()
	for i, m := range todo {
		if !g.waitForQuiet(ctx, closed) {
			out.left = len(todo) - i
			break
		}
		p, err := principal.Member(m.ID)
		if err != nil {
			continue
		}
		r, err := s.runREM(ctx, p, g.config.Brain.REMPruneAgeDays, g.config.Brain.REMSalienceDecayRate, dryRun)
		if !dryRun {
			if g.memberREMLast == nil {
				g.memberREMLast = map[string]time.Time{}
			}
			g.memberREMLast[m.ID] = time.Now()
		}
		if err != nil {
			// The error may name a key: it is the member's, the log is not.
			out.failed++
			g.logger.Warn("REM failed on a member's brain", "component", "housekeeping", "principal", m.ID, "error_type", fmt.Sprintf("%T", err))
			continue
		}
		out.cleaned++
		out.add(r)
	}
	return out
}

func (m *membersREM) add(r *rem.REMReport) {
	if r.Consolidation != nil {
		m.promoted += len(r.Consolidation.Promoted)
		m.merged += len(r.Consolidation.Merged)
	}
	if r.Pruning != nil {
		m.archived += len(r.Pruning.Archived)
		m.expired += r.Pruning.ExpiredDeleted
		m.cold += r.Pruning.ColdEvicted
		m.reflections += r.Pruning.ReflectionsGroomed
	}
	if r.Integration != nil {
		m.relationships += r.Integration.RelationshipsCreated
	}
}

// nightWindowClosed returns a check that says the night window has closed.
// Work started outside the window (by hand) is not bounded by it.
func (g *Gateway) nightWindowClosed() func() bool {
	w, err := maintenance.SchedulerWindow(g.config)
	if err != nil || !w.Contains(time.Now()) {
		return func() bool { return false }
	}
	return func() bool { return !w.Contains(time.Now()) }
}

// waitForQuiet waits until no live turn runs; false when ctx is over or
// closed says to stop first.
func (g *Gateway) waitForQuiet(ctx context.Context, closed func() bool) bool {
	for {
		if ctx.Err() != nil || closed() {
			return false
		}
		if g.housekeepingBusy() == "" {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(memberREMPoll):
		}
	}
}

// runREM runs one cycle on member p's Brain, holding their write lock.
func (s *memberStores) runREM(ctx context.Context, p principal.Principal, pruneAgeDays int, decay float64, dryRun bool) (rep *rem.REMReport, err error) {
	b, _, st, release, err := s.acquireBrain(p)
	if err != nil {
		return nil, err
	}
	defer release()
	st.writeMu.Lock()
	defer st.writeMu.Unlock()
	mem, err := s.check(p)
	if err != nil {
		return nil, err
	}
	defer func() {
		if r := recover(); r != nil { // one member's data never ends the night
			rep, err = nil, fmt.Errorf("panic: %T", r)
		}
	}()
	room := mem.Limits.Effective().MaxBrainEntries * memberREMRoomPercent / 100
	mem.Limits.MaxBrainEntries = max(room, 1)
	m := &memberBrain{s: s, p: p}
	phases := memberREMPhases
	if !s.reflectionOn(p) {
		// They turned the assistant's own notes off (/reflection).
		phases = slices.DeleteFunc(slices.Clone(phases), func(ph string) bool { return ph == "reflect" })
	}
	return rem.NewREMCycle(b, b.DB(), rem.REMConfig{
		PruneAgeDays:      pruneAgeDays,
		SalienceDecayRate: decay,
		MaxLTMEntries:     mem.Limits.MaxBrainEntries,
		NoFiles:           true,
		Admit: func(ctx context.Context, key, value string) error {
			return m.checkLTM(ctx, b, mem, []string{key}, []string{value})
		},
	}).Run(ctx, phases, dryRun)
}

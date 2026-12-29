package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/brain"
	"conduit/internal/brain/rem"
	"conduit/internal/config"
	"conduit/internal/housekeeping"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/sessions"
	"conduit/internal/tools/types"
)

func memberFacts(t *testing.T, s *memberStores, p principal.Principal, query string) int {
	t.Helper()
	b, _, _, release, err := s.acquireBrain(p)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	var n int
	if err := b.DB().QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func ageFacts(t *testing.T, s *memberStores, p principal.Principal, prefix string) {
	t.Helper()
	b, _, _, release, err := s.acquireBrain(p)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := b.DB().Exec(`UPDATE brain_ltm SET created_at='2020-01-01 00:00:00', accessed_at='2020-01-01 00:00:00', access_count=1 WHERE key LIKE ?`, prefix+"%"); err != nil {
		t.Fatal(err)
	}
}

func withOwnerREM(t *testing.T) {
	oldRun, oldAvail, oldPoll := remRun, remAvailable, memberREMPoll
	remAvailable = func(*Gateway) bool { return true }
	remRun = func(*Gateway, context.Context, []string, bool) (*rem.REMReport, error) { return &rem.REMReport{}, nil }
	memberREMPoll = time.Millisecond
	t.Cleanup(func() { remRun, remAvailable, memberREMPoll = oldRun, oldAvail, oldPoll })
}

// A night makes room in a full brain (old unused facts go to the archive),
// then keeps the hot working memory; the other member's brain, a disabled
// member's and one with memory off are left alone; the report has counts
// and no member id.
func TestMemberREM_MakesRoomAndStaysApart(t *testing.T) {
	gw, stores, root := newPhase2Stores(t)
	withOwnerREM(t)
	gw.config.Brain.REMPruneAgeDays = 30
	setTestMemberLimits(t, root, "m_ana", members.Limits{Memory: true, MaxBrainEntries: 20})
	ctx := context.Background()
	ana, bo := mustMember(t, "m_ana"), mustMember(t, "m_bo")
	a := stores.For(ana).Brain
	for i := 0; i < 20; i++ {
		if err := a.Store(ctx, fmt.Sprintf("old.%02d", i), "x", types.BrainTierLongTerm, "file:/nowhere/x.md"); err != nil {
			t.Fatal(err)
		}
	}
	ageFacts(t, stores, ana, "old.1")
	if err := a.Store(ctx, "hot", "keep me", types.BrainTierWorking, "tool"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := a.Get(ctx, "hot"); err != nil {
			t.Fatal(err)
		}
	}
	if err := stores.For(bo).Brain.Store(ctx, "bo.fact", "y", types.BrainTierLongTerm, "tool"); err != nil {
		t.Fatal(err)
	}
	ageFacts(t, stores, bo, "bo")

	dry := gw.runREMCycle(ctx, true)
	if memberFacts(t, stores, ana, `SELECT COUNT(*) FROM brain_ltm`) != 20 || dry.Removed != 0 {
		t.Fatalf("a dry run changed something: %+v", dry)
	}
	res := gw.runREMCycle(ctx, false)
	if !res.OK || len(res.Warnings) != 0 || res.Removed != 10 {
		t.Fatalf("result = %+v", res)
	}
	if n := memberFacts(t, stores, ana, `SELECT COUNT(*) FROM brain_archive WHERE reason='cold'`); n != 10 {
		t.Fatalf("%d facts archived", n)
	}
	if n := memberFacts(t, stores, ana, `SELECT COUNT(*) FROM brain_ltm WHERE key='hot'`); n != 1 {
		t.Fatal("the hot fact was not kept")
	}
	if n := memberFacts(t, stores, bo, `SELECT COUNT(*) FROM brain_ltm`); n != 1 {
		t.Fatal("a brain with room lost a fact")
	}
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), "m_ana") || strings.Contains(string(raw), "old.") || !strings.Contains(res.Summary, "2 brain(s) done") {
		t.Fatalf("report = %s", raw)
	}

	setMemberDisabled(t, root, "m_ana")
	setTestMemberMemory(t, root, "m_bo", false)
	if m := gw.runMembersREM(ctx, false); m.cleaned+m.failed+m.left != 0 {
		t.Fatalf("ran for members who may not: %+v", m)
	}
}

// The cycle never fills a brain past its room, whatever is hot.
func TestMemberREM_KeepsTheCap(t *testing.T) {
	gw, stores, root := newPhase2Stores(t)
	withOwnerREM(t)
	setTestMemberLimits(t, root, "m_ana", members.Limits{Memory: true, MaxBrainEntries: 10})
	ctx := context.Background()
	a := stores.For(mustMember(t, "m_ana")).Brain
	for i := 0; i < 15; i++ {
		k := fmt.Sprintf("wm.%02d", i)
		if err := a.Store(ctx, k, "x", types.BrainTierWorking, "tool"); err != nil {
			t.Fatal(err)
		}
		for j := 0; j < 5; j++ {
			_, _ = a.Get(ctx, k)
		}
	}
	gw.runREMCycle(ctx, false)
	if n := memberFacts(t, stores, mustMember(t, "m_ana"), `SELECT COUNT(*) FROM brain_ltm`); n != 9 {
		t.Fatalf("%d facts, want 9", n)
	}
}

// One damaged brain does not stop the next one, a closed window leaves the
// rest for the next night, first in line; a live turn holds the run back.
func TestMemberREM_FailureWindowAndTurns(t *testing.T) {
	gw, stores, root := newPhase2Stores(t)
	withOwnerREM(t)
	ctx := context.Background()
	for _, id := range []string{"m_ana", "m_bo"} {
		if err := stores.For(mustMember(t, id)).Brain.Store(ctx, "k", "v", types.BrainTierLongTerm, "tool"); err != nil {
			t.Fatal(err)
		}
	}
	stores.drop("m_ana")
	dir := filepath.Join(root, "members", "m_ana")
	for _, f := range []string{memberBrainFile + "-wal", memberBrainFile + "-shm"} {
		_ = os.Remove(filepath.Join(dir, f))
	}
	if err := os.WriteFile(filepath.Join(dir, memberBrainFile), []byte(strings.Repeat("not a database ", 500)), 0o600); err != nil {
		t.Fatal(err)
	}
	if m := gw.runMembersREM(ctx, false); m.failed != 1 || m.cleaned != 1 {
		t.Fatalf("%+v", m)
	}
	res := housekeeping.Result{OK: true}
	membersREM{failed: 1, cleaned: 1}.addTo(&res)
	if !res.OK || len(res.Warnings) != 1 {
		t.Fatalf("%+v", res)
	}

	mustSession(t, gw.sessions, "live", "u", "websocket")
	_ = gw.sessions.UpdateSessionState("live", sessions.SessionStateProcessing, nil)
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if m := gw.runMembersREM(short, false); m.left != 2 || m.cleaned != 0 {
		t.Fatalf("during a live turn: %+v", m)
	}
	_ = gw.sessions.UpdateSessionState("live", sessions.SessionStateIdle, nil)

	calls := 0
	if gw.waitForQuiet(ctx, func() bool { calls++; return true }) || calls != 1 {
		t.Fatal("ran after the window closed")
	}
}

// Working memory and the scratchpad survive the closing of an idle Brain,
// and neither a disable nor memory off; a hot idle fact is promoted within
// the member's limits only.
func TestMemberStores_WorkingMemoryLikeTheOwners(t *testing.T) {
	_, stores, root := newPhase2Stores(t)
	stores.maxOpen = 1
	ctx := context.Background()
	ana, bo := mustMember(t, "m_ana"), mustMember(t, "m_bo")
	a := stores.For(ana).Brain
	if err := a.Store(ctx, "now", "packing", types.BrainTierWorking, "tool"); err != nil {
		t.Fatal(err)
	}
	if err := a.Push(ctx, "", "socks"); err != nil {
		t.Fatal(err)
	}
	if err := stores.For(bo).Brain.Store(ctx, "b", "2", types.BrainTierLongTerm, "tool"); err != nil {
		t.Fatal(err)
	}
	if e, err := a.Get(ctx, "now"); err != nil || e == nil || e.Value != "packing" {
		t.Fatalf("working memory after an idle close = %+v %v", e, err)
	}
	if v, err := a.Peek(ctx, ""); err != nil || v != "socks" {
		t.Fatalf("scratchpad after an idle close = %q %v", v, err)
	}
	if _, err := stores.For(bo).Brain.Get(ctx, "b"); err != nil { // closes ana's again
		t.Fatal(err)
	}
	setTestMemberMemory(t, root, "m_ana", false)
	stores.sweep()
	setTestMemberMemory(t, root, "m_ana", true)
	if e, _ := a.Get(ctx, "now"); e != nil {
		t.Fatal("working memory survived memory off")
	}

	gate := stores.promoteIdle("m_ana")
	b, _, _, release, err := stores.acquireBrain(ana)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	stored := 0
	store := func() error { stored++; return nil }
	if err := gate(b, brain.Entry{Key: "k", Value: "v"}, store); err != nil || stored != 1 {
		t.Fatalf("promotion refused: %v", err)
	}
	setTestMemberLimits(t, root, "m_ana", members.Limits{Memory: true, MaxStoreBytes: 10})
	if err := gate(b, brain.Entry{Key: "k", Value: "v"}, store); err == nil || stored != 1 {
		t.Fatal("promoted past the member's limits")
	}
	if len(memberBrainOptions(config.BrainConfig{AutoPromote: true}, gate)) != len(memberBrainOptions(config.BrainConfig{}, gate))+1 {
		t.Fatal("auto promotion does not follow the config")
	}
}

package activity

import (
	"context"
	"os/exec"
	"sort"
	"time"
)

// ProcTag says who started a child process.
type ProcTag struct {
	// Owner is "Bash", "plugin <name>" and the like.
	Owner string `json:"owner"`
	// Session and TurnID are the turn it runs for, when there is one.
	Session string    `json:"session,omitempty"`
	TurnID  string    `json:"turn_id,omitempty"`
	Since   time.Time `json:"since"`
}

// Run is cmd.Run that records the process as owner's while it lives.
func Run(ctx context.Context, cmd *exec.Cmd, owner string) error {
	return std.Run(ctx, cmd, owner)
}

// Run is cmd.Run that records the process as owner's while it lives.
func (t *Tracker) Run(ctx context.Context, cmd *exec.Cmd, owner string) (err error) {
	if t != nil {
		start := t.now()
		defer func() { t.recordRun(owner, start, err != nil) }()
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	if t != nil {
		tag := ProcTag{Owner: owner, Since: t.now()}
		if tn := TurnFrom(ctx); tn != nil {
			tag.Session, tag.TurnID = tn.session, tn.id
		}
		pid := cmd.Process.Pid
		t.mu.Lock()
		t.procs[pid] = tag
		t.mu.Unlock()
		// After Wait the pid may belong to someone else.
		defer func() {
			t.mu.Lock()
			delete(t.procs, pid)
			t.mu.Unlock()
		}()
	}
	return cmd.Wait()
}

// RunStats counts an owner's processes since the gateway started.
type RunStats struct {
	Runs   int       `json:"runs"`
	Errors int       `json:"errors"`
	LastAt time.Time `json:"last_at,omitzero"`
	// LastSeconds is the latest run's time, SlowSeconds the 95th
	// percentile of the last runSamples.
	LastSeconds float64 `json:"last_seconds"`
	SlowSeconds float64 `json:"p95_seconds"`

	recent []float64
}

// runSamples is how many run times a p95 is taken over.
const runSamples = 100

func (t *Tracker) recordRun(owner string, start time.Time, failed bool) {
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.runs[owner]
	if s == nil {
		s = &RunStats{}
		t.runs[owner] = s
	}
	s.Runs++
	if failed {
		s.Errors++
	}
	s.LastAt, s.LastSeconds = now, now.Sub(start).Seconds()
	if len(s.recent) >= runSamples {
		s.recent = append(s.recent[:0], s.recent[1:]...)
	}
	s.recent = append(s.recent, s.LastSeconds)
}

// Runs returns the process counts by owner.
func (t *Tracker) Runs() map[string]RunStats {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]RunStats, len(t.runs))
	for owner, s := range t.runs {
		v := *s
		sorted := append([]float64(nil), s.recent...)
		sort.Float64s(sorted)
		v.SlowSeconds, v.recent = quantile(sorted, 0.95), nil
		out[owner] = v
	}
	return out
}

// Procs returns the tagged processes by pid.
func (t *Tracker) Procs() map[int]ProcTag {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[int]ProcTag, len(t.procs))
	for pid, tag := range t.procs {
		out[pid] = tag
	}
	return out
}

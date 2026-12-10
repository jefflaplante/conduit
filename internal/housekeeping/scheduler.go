package housekeeping

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"time"
)

// DefaultTick is how often the in-process scheduler wakes to look for due
// tasks; each wait gets up to a fifth of it as jitter.
const DefaultTick = 5 * time.Minute

// Scheduler is the in-process trigger: inside its window, it runs the due
// non-legacy tasks through the Runner, under the same lease as
// `conduit maintenance run`.
type Scheduler struct {
	Runner *Runner
	Window Window
	// Busy, when set, says why not to run now ("" = go): the gateway
	// passes draining and turns-in-progress checks. It is asked before the
	// run and before every task.
	Busy func() string
	Tick time.Duration // 0 = DefaultTick
	// After, when set, is called with every run's report (the gateway
	// caches the inventory and logs).
	After func(*RunReport, error)

	mu      sync.Mutex
	last    *RunReport
	lastErr error
	lastAt  time.Time
}

// LastScheduled is the scheduler's newest run.
type LastScheduled struct {
	At     time.Time
	Report *RunReport
	Err    error
}

// LastRun returns the newest run that did something (zero At: none yet).
func (s *Scheduler) LastRun() LastScheduled {
	s.mu.Lock()
	defer s.mu.Unlock()
	return LastScheduled{At: s.lastAt, Report: s.last, Err: s.lastErr}
}

// gate stops the run outside the window or when Busy says so.
func (s *Scheduler) gate(now time.Time) string {
	if !s.Window.Contains(now) {
		return "outside the maintenance window " + s.Window.String()
	}
	if s.Busy != nil {
		if why := s.Busy(); why != "" {
			return why
		}
	}
	// A `conduit maintenance run` waiting for the lease goes first: the
	// scheduler stops between tasks and releases it.
	return WaiterGate(s.Runner)(now)
}

// WaiterGate is a Request.Gate that stops a run between tasks while
// another holder (a CLI run) waits for the lease.
func WaiterGate(r *Runner) func(time.Time) string {
	return func(now time.Time) string {
		w, ok := r.Lease.(Waiters)
		if !ok {
			return ""
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if info, err := w.Waiting(ctx, now); err == nil && info != nil && info.Holder != r.Holder {
			return "yielding to " + info.Holder + ", waiting for the lease"
		}
		return ""
	}
}

// RunOnce runs once: nothing outside the window or when busy, else the due
// tasks. It returns the report (nil when nothing ran) and the error.
func (s *Scheduler) RunOnce(ctx context.Context) (*RunReport, error) {
	if s.gate(s.Runner.now()) != "" {
		return nil, nil
	}
	rep, err := s.Runner.Run(ctx, Request{Trigger: TriggerScheduler, Gate: s.gate, Host: HostGateway})
	if errors.Is(err, ErrBusy) || errors.Is(err, ErrLeaseHeld) {
		// Someone else is doing it; not a failure.
		return nil, nil
	}
	if rep == nil && err == nil {
		return nil, nil
	}
	if rep != nil && len(rep.Runs) == 0 && rep.Stopped == "" {
		return nil, nil // nothing was due
	}
	s.mu.Lock()
	s.last, s.lastErr, s.lastAt = rep, err, s.Runner.now()
	s.mu.Unlock()
	if s.After != nil {
		s.After(rep, err)
	}
	return rep, err
}

// Start runs the loop until ctx ends; the returned func waits for it.
func (s *Scheduler) Start(ctx context.Context) (wait func()) {
	tick := s.Tick
	if tick <= 0 {
		tick = DefaultTick
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			d := tick + time.Duration(rand.Int64N(int64(tick)/5+1))
			t := time.NewTimer(d)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
			_, _ = s.RunOnce(ctx)
		}
	}()
	return func() { <-done }
}

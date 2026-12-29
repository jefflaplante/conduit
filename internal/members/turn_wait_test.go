package members

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

// entryOf reads one fixed registry entry.
func entryOf(m Member) func() (Member, Route, error) {
	return func() (Member, Route, error) { return m, Route{Model: "sonnet"}, nil }
}

func waiters(s *Store, id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if slot := s.usage.slots[id]; slot != nil {
		return len(slot.waiters)
	}
	return -1 // the slot is free
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("never: %s", what)
}

// waitingTurn starts a turn that has to wait and returns once it is queued.
func waitingTurn(t *testing.T, s *Store, ctx context.Context, id string, entry func() (Member, Route, error), stop func() error) <-chan func() error {
	t.Helper()
	before := waiters(s, id)
	out := make(chan func() error, 1)
	go func() {
		_, _, release, err := s.AdmitTurn(ctx, id, entry, TurnWait{Max: 5 * time.Second, Stop: stop})
		out <- func() error {
			if err == nil {
				release()
			}
			return err
		}
	}()
	eventually(t, "the turn is queued", func() bool { return waiters(s, id) == before+1 })
	return out
}

func outcome(t *testing.T, c <-chan func() error) error {
	t.Helper()
	select {
	case done := <-c:
		return done()
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting turn never ended")
		return nil
	}
}

func TestTurnWaitFirstComeFirstServed(t *testing.T) {
	s := NewStore(t.TempDir())
	m := Member{ID: "m_ana"}
	release := admit(t, s, m, "sonnet")

	order := make(chan int, MaxTurnWaiters)
	var running atomic.Int32
	for i := 0; i < MaxTurnWaiters; i++ {
		var told atomic.Int32
		go func() {
			_, _, rel, err := s.AdmitTurn(context.Background(), m.ID, entryOf(m), TurnWait{Max: 5 * time.Second, Waiting: func() { told.Add(1) }})
			if err != nil {
				t.Errorf("waiter %d: %v", i, err)
				order <- -1
				return
			}
			if n := running.Add(1); n != 1 || told.Load() != 1 {
				t.Errorf("waiter %d: %d turns running, told %d times", i, n, told.Load())
			}
			order <- i
			running.Add(-1)
			rel()
		}()
		eventually(t, fmt.Sprintf("waiter %d is queued", i), func() bool { return waiters(s, m.ID) == i+1 })
	}
	// One more than the bound is refused at once.
	if _, _, _, err := s.AdmitTurn(context.Background(), m.ID, entryOf(m), TurnWait{Max: time.Minute}); !errors.Is(err, ErrBusy) {
		t.Fatalf("turn beyond the bound = %v", err)
	}
	// Another member does not wait for this one.
	admit(t, s, Member{ID: "m_bo"}, "sonnet")()

	release()
	for want := 0; want < MaxTurnWaiters; want++ {
		if got := <-order; got != want {
			t.Fatalf("turn %d ran in place %d", got, want)
		}
	}
	eventually(t, "the slot is free", func() bool { return waiters(s, m.ID) == -1 })
	if l, _ := s.Ledger(m.ID); len(l.Turns) != 1+MaxTurnWaiters {
		t.Fatalf("%d turns counted, want %d (a refused one is not)", len(l.Turns), 1+MaxTurnWaiters)
	}
}

// Whatever ends a wait leaves the queue as if the turn had never come: it
// is not counted and the next turn gets the slot.
func TestTurnWaitEndsEarly(t *testing.T) {
	s := NewStore(t.TempDir())
	m := Member{ID: "m_ana"}
	release := admit(t, s, m, "sonnet")
	errStop, errOff := errors.New("draining"), errors.New("disabled")

	ctx, cancel := context.WithCancel(context.Background())
	cancelled := waitingTurn(t, s, ctx, m.ID, entryOf(m), nil)
	var draining, disabled atomic.Bool
	drained := waitingTurn(t, s, context.Background(), m.ID, entryOf(m), func() error {
		if draining.Load() {
			return errStop
		}
		return nil
	})
	off := waitingTurn(t, s, context.Background(), m.ID, func() (Member, Route, error) {
		if disabled.Load() {
			return Member{}, Route{}, errOff
		}
		return m, Route{Model: "sonnet"}, nil
	}, nil)
	last := waitingTurn(t, s, context.Background(), m.ID, entryOf(m), nil)

	cancel()
	if err := outcome(t, cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled wait = %v", err)
	}
	draining.Store(true)
	if err := outcome(t, drained); !errors.Is(err, errStop) {
		t.Fatalf("drained wait = %v", err)
	}
	disabled.Store(true)
	if err := outcome(t, off); !errors.Is(err, errOff) {
		t.Fatalf("disabled wait = %v", err)
	}
	if _, _, _, err := s.AdmitTurn(context.Background(), m.ID, entryOf(m), TurnWait{Max: 5 * time.Millisecond}); !errors.Is(err, ErrBusy) {
		t.Fatalf("wait past its limit = %v", err)
	}
	release()
	if err := outcome(t, last); err != nil {
		t.Fatalf("the turn still waiting = %v", err)
	}
	if l, _ := s.Ledger(m.ID); len(l.Turns) != 2 {
		t.Fatalf("%d turns counted, want 2", len(l.Turns))
	}
	if n := waiters(s, m.ID); n != -1 {
		t.Fatalf("the slot is still taken (%d waiting)", n)
	}
}

// A turn is judged by the entry as it is when its wait is over, and by the
// money the turn before it spent.
func TestTurnWaitChecksAgain(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(s *Store, m *Member)
		want   error
	}{
		"spent":  {func(s *Store, m *Member) { _ = s.AddCost("m_ana", 0.95) }, ErrDailyBudget},
		"budget": {func(s *Store, m *Member) { m.Limits.DailyUSD = 0.05 }, ErrDailyBudget},
		"rate":   {func(s *Store, m *Member) { m.Limits.MaxTurnsPerHour = 1 }, ErrTurnRate},
		"model":  {func(s *Store, m *Member) { m.Limits.Models = []string{"haiku"} }, ErrModel},
	} {
		t.Run(name, func(t *testing.T) {
			s := NewStore(t.TempDir())
			m := Member{ID: "m_ana", Limits: Limits{DailyUSD: 1}}
			release := admit(t, s, m, "sonnet")
			var changed atomic.Pointer[Member]
			waiting := waitingTurn(t, s, context.Background(), m.ID, func() (Member, Route, error) {
				if c := changed.Load(); c != nil {
					return *c, Route{Model: "sonnet"}, nil
				}
				return m, Route{Model: "sonnet"}, nil
			}, nil)
			now := m
			tc.change(s, &now)
			changed.Store(&now)
			release()
			if err := outcome(t, waiting); !errors.Is(err, tc.want) {
				t.Fatalf("after the wait: %v, want %v", err, tc.want)
			}
			if n := waiters(s, m.ID); n != -1 {
				t.Fatal("a refused turn kept the slot")
			}
		})
	}
}

// Many turns coming, giving up and running at once never run together and
// never lose the slot (run with -race).
func TestTurnWaitStress(t *testing.T) {
	s := NewStore(t.TempDir())
	m := Member{ID: "m_ana", Limits: Limits{MaxTurnsPerHour: 100000}}
	var running atomic.Int32
	done := make(chan struct{})
	const n = 200
	for i := 0; i < n; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(i%7)*time.Millisecond)
			defer cancel()
			_, _, rel, err := s.AdmitTurn(ctx, m.ID, entryOf(m), TurnWait{Max: time.Duration(i%5+1) * time.Millisecond})
			if err != nil {
				return
			}
			if running.Add(1) != 1 {
				t.Error("two turns of a member at once")
			}
			time.Sleep(100 * time.Microsecond)
			running.Add(-1)
			rel()
		}()
	}
	for i := 0; i < n; i++ {
		<-done
	}
	if w := waiters(s, m.ID); w != -1 {
		t.Fatalf("the slot leaked (%d waiting)", w)
	}
}

func TestSplitModel(t *testing.T) {
	for in, want := range map[string][2]string{
		"anthropic/claude-haiku-4-5": {"anthropic", "claude-haiku-4-5"},
		"Local/org/name":             {"local", "org/name"},
	} {
		if p, m, err := SplitModel(in); err != nil || p != want[0] || m != want[1] {
			t.Errorf("SplitModel(%q) = %q %q %v", in, p, m, err)
		}
	}
	for _, bad := range []string{"", "haiku", "/haiku", "anthropic/", "a b/c", "a/b c"} {
		if _, _, err := SplitModel(bad); err == nil {
			t.Errorf("SplitModel(%q) accepted", bad)
		}
	}
}

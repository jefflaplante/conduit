package housekeeping

import (
	"context"
	"sort"
	"sync"
	"time"
)

// memHistory is an in-memory History.
type memHistory struct {
	mu   sync.Mutex
	runs []Run
}

func (h *memHistory) Record(_ context.Context, r Run) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	r.ID = int64(len(h.runs) + 1)
	h.runs = append(h.runs, r)
	return nil
}

func (h *memHistory) States(context.Context) (map[string]TaskState, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	rs := append([]Run(nil), h.runs...)
	sort.SliceStable(rs, func(i, j int) bool { return rs[i].ID > rs[j].ID })
	return FoldStates(rs), nil
}

func (h *memHistory) Latest(_ context.Context, task string) (*Run, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := len(h.runs) - 1; i >= 0; i-- {
		if h.runs[i].Task == task && len(h.runs[i].Details) > 0 && h.runs[i].Outcome == OutcomeOK {
			r := h.runs[i]
			return &r, nil
		}
	}
	return nil, nil
}

func (h *memHistory) all() []Run {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]Run(nil), h.runs...)
}

// memLease is an in-memory Lease with the SQL lease's rules.
type memLease struct {
	mu        sync.Mutex
	cur       *LeaseInfo
	waiter    *LeaseInfo
	renewErr  error   // returned by every renewal once renewErrs is used up
	renewErrs []error // returned by the next renewals, in order
	renewals  int
	released  int
}

func (l *memLease) MarkWaiting(_ context.Context, holder string, _, until time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.waiter = &LeaseInfo{Holder: holder, Expires: until}
	return nil
}

func (l *memLease) ClearWaiting(_ context.Context, holder string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.waiter != nil && l.waiter.Holder == holder {
		l.waiter = nil
	}
	return nil
}

func (l *memLease) Waiting(_ context.Context, now time.Time) (*LeaseInfo, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.waiter == nil || !l.waiter.Expires.After(now) {
		return nil, nil
	}
	w := *l.waiter
	return &w, nil
}

func (l *memLease) Acquire(_ context.Context, holder string, now time.Time, ttl time.Duration) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cur != nil && l.cur.Holder != holder && l.cur.Expires.After(now) {
		return &LeaseHeldError{Info: *l.cur}
	}
	l.cur = &LeaseInfo{Holder: holder, Acquired: now, Expires: now.Add(ttl)}
	return nil
}

func (l *memLease) Renew(_ context.Context, holder string, now time.Time, ttl time.Duration) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.renewals++
	if len(l.renewErrs) > 0 {
		err := l.renewErrs[0]
		l.renewErrs = l.renewErrs[1:]
		if err != nil {
			return err
		}
	} else if l.renewErr != nil {
		return l.renewErr
	}
	if l.cur == nil || l.cur.Holder != holder {
		return ErrLeaseHeld
	}
	l.cur.Expires = now.Add(ttl)
	return nil
}

func (l *memLease) Release(_ context.Context, holder string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cur != nil && l.cur.Holder == holder {
		l.cur = nil
		l.released++
	}
	return nil
}

func (l *memLease) Current(_ context.Context, now time.Time) (*LeaseInfo, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cur == nil || !l.cur.Expires.After(now) {
		return nil, nil
	}
	c := *l.cur
	return &c, nil
}

// clock is a settable time source.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// testTask counts runs and returns a fixed result.
type testTask struct {
	spec  Spec
	mu    sync.Mutex
	runs  int
	dry   []bool
	fn    func(ctx context.Context) Result
	block chan struct{}
}

func (t *testTask) Spec() Spec { return t.spec }

func (t *testTask) Run(ctx context.Context, dry bool) Result {
	t.mu.Lock()
	t.runs++
	t.dry = append(t.dry, dry)
	t.mu.Unlock()
	if t.block != nil {
		<-t.block
	}
	if t.fn != nil {
		return t.fn(ctx)
	}
	return Result{OK: true, Summary: "done"}
}

func (t *testTask) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.runs
}

func newTestTask(name string, every time.Duration) *testTask {
	return &testTask{spec: Spec{Name: name, Description: "test " + name, Every: every, Policy: PolicyOn, DryRun: true}}
}

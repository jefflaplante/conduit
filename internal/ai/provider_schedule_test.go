package ai

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/principal"
)

// setVar changes a package variable for one test.
func setVar[T any](t *testing.T, v *T, to T) {
	t.Helper()
	old := *v
	*v = to
	t.Cleanup(func() { *v = old })
}

func personCtx(who string) context.Context {
	if who == "owner" {
		return principal.With(context.Background(), principal.Owner)
	}
	p, err := principal.Member("m_" + who)
	if err != nil {
		panic(err)
	}
	return principal.With(context.Background(), p)
}

// slotBench drives a pool by hand: calls start when they get a slot and
// end when the test says so.
type slotBench struct {
	t  *testing.T
	th *ProviderThrottle

	mu      sync.Mutex
	started []string
	ends    map[string]func()
}

func newSlotBench(t *testing.T, p config.ProviderConfig) *slotBench {
	p.Name = "local"
	return &slotBench{t: t, th: NewProviderThrottle([]config.ProviderConfig{p}), ends: map[string]func(){}}
}

func (b *slotBench) stats() ProviderSlotStats { return b.th.Snapshot()[0] }

// call asks for a slot as name and returns once it started or is queued.
func (b *slotBench) call(ctx context.Context, name string) {
	b.t.Helper()
	before := int64(0)
	if s := b.th.Snapshot(); len(s) > 0 {
		before = s[0].InFlight + s[0].Waiting + s[0].WaitingBackground
	}
	go func() {
		release, err := b.th.Acquire(ctx, "local", "m")
		b.mu.Lock()
		defer b.mu.Unlock()
		if err != nil {
			b.started = append(b.started, name+":"+errors.Unwrap(err).Error())
			return
		}
		b.started = append(b.started, name)
		b.ends[name] = release
	}()
	b.until(name+" asked", func() bool {
		s := b.th.Snapshot()
		return len(s) > 0 && s[0].InFlight+s[0].Waiting+s[0].WaitingBackground > before
	})
}

func (b *slotBench) until(what string, ok func() bool) {
	b.t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			b.t.Fatalf("timed out: %s (started %v)", what, b.order())
		}
	}
}

func (b *slotBench) order() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.started)
}

// waitStarted waits until name runs.
func (b *slotBench) waitStarted(name string) {
	b.t.Helper()
	b.until(name+" started", func() bool { return slices.Contains(b.order(), name) })
}

// end finishes a running call and waits for want to start in its place.
func (b *slotBench) end(name, want string) {
	b.t.Helper()
	b.waitStarted(name)
	b.mu.Lock()
	release, n := b.ends[name], len(b.started)
	b.mu.Unlock()
	release()
	if want == "" {
		time.Sleep(20 * time.Millisecond)
		if got := b.order(); len(got) != n {
			b.t.Fatalf("after %s: %v started, want nothing", name, got[n:])
		}
		return
	}
	b.until(want+" after "+name, func() bool { return len(b.order()) > n })
	if got := b.order()[n]; got != want {
		b.t.Fatalf("after %s: %s started, want %s", name, got, want)
	}
}

// The owner runs ten sub-agents on four slots, two members chat and a
// nightly job waits: members get the next slots, the job comes last and
// never takes the last slot.
func TestSchedule_FairBetweenPeople(t *testing.T) {
	setVar(t, &waiterRecheck, 5*time.Millisecond)
	b := newSlotBench(t, config.ProviderConfig{MaxConcurrent: 4})
	for i := range 10 {
		b.call(personCtx("owner"), fmt.Sprint("sub", i))
	}
	b.call(WithBackground(personCtx("owner")), "nightly")
	b.call(personCtx("alice"), "alice1")
	b.call(personCtx("bob"), "bob1")
	b.call(personCtx("alice"), "alice2")
	if s := b.stats(); s.InFlight != 4 || s.Waiting != 9 || s.WaitingBackground != 1 {
		t.Fatalf("stats %+v", s)
	}
	b.end("sub0", "alice1") // nobody of alice's or bob's runs: arrival decides
	b.end("sub1", "bob1")
	b.end("sub2", "sub4") // one each: the owner was served longest ago
	b.end("sub3", "alice2")
	b.end("alice1", "sub5")
	b.end("alice2", "sub6")
	b.end("bob1", "sub7")
	b.end("sub4", "sub8")
	b.end("sub5", "sub9")
	b.end("sub6", "") // three run: the free slot is kept for a person
	b.end("sub7", "nightly")
	b.call(personCtx("bob"), "bob2")
	b.waitStarted("bob2")
}

func TestSchedule_MaxPerPerson(t *testing.T) {
	setVar(t, &waiterRecheck, 5*time.Millisecond)
	b := newSlotBench(t, config.ProviderConfig{MaxConcurrent: 4, MaxPerPerson: 2})
	for i := range 3 {
		b.call(personCtx("owner"), fmt.Sprint("sub", i))
	}
	if s := b.stats(); s.InFlight != 2 || s.Waiting != 1 {
		t.Fatalf("stats %+v", s)
	}
	b.call(WithBackground(personCtx("owner")), "job") // two slots free, nobody waits for one
	b.waitStarted("job")
	b.end("sub0", "sub2")
}

func TestSchedule_BackgroundOnOneSlot(t *testing.T) {
	setVar(t, &waiterRecheck, 5*time.Millisecond)
	setVar(t, &backgroundIdle, 100*time.Millisecond)
	b := newSlotBench(t, config.ProviderConfig{MaxConcurrent: 1})
	b.call(personCtx("alice"), "round1")
	b.call(WithBackground(personCtx("owner")), "job")
	b.end("round1", "") // the turn's next round may follow
	b.call(personCtx("alice"), "round2")
	b.waitStarted("round2")
	b.end("round2", "")
	b.waitStarted("job") // idle for a while
}

// A job that waited long enough goes before one waiting person, never
// before two, and one at a time.
func TestSchedule_BackgroundAges(t *testing.T) {
	setVar(t, &waiterRecheck, 5*time.Millisecond)
	setVar(t, &backgroundAge, 50*time.Millisecond)
	b := newSlotBench(t, config.ProviderConfig{MaxConcurrent: 1})
	b.call(personCtx("owner"), "o1")
	b.call(WithBackground(personCtx("owner")), "job1")
	b.call(WithBackground(personCtx("owner")), "job2")
	b.call(personCtx("alice"), "a1")
	b.call(personCtx("bob"), "b1")
	time.Sleep(60 * time.Millisecond)
	b.end("o1", "a1")
	b.end("a1", "job1")
	b.call(personCtx("alice"), "a2")
	b.end("job1", "b1")
	b.end("b1", "job2")
	b.end("job2", "a2")
}

// A waiter that gives up frees its place; a slot granted in the same moment
// is handed on. Under the race detector.
func TestSchedule_NoSlotIsLost(t *testing.T) {
	setVar(t, &waiterRecheck, time.Millisecond)
	setVar(t, &backgroundIdle, 0)
	th := NewProviderThrottle([]config.ProviderConfig{{Name: "local", MaxConcurrent: 3}})
	var wg sync.WaitGroup
	for i := range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := WithQueueTimeout(personCtx([]string{"owner", "alice", "bob"}[i%3]), time.Duration(i%7+1)*time.Millisecond, time.Duration(i%5)*time.Millisecond)
			defer cancel()
			if i%4 == 0 {
				ctx = WithBackground(ctx)
			}
			release, err := th.Acquire(ctx, "local", "m")
			if err != nil {
				return
			}
			time.Sleep(time.Duration(i%3) * 100 * time.Microsecond)
			release()
			release()
		}()
	}
	wg.Wait()
	s := th.Snapshot()[0]
	if s.InFlight != 0 || s.Waiting != 0 || s.WaitingBackground != 0 || s.Acquired+s.Abandoned != 200 {
		t.Fatalf("stats %+v", s)
	}
	for range 3 { // all three slots are still there
		if _, err := th.Acquire(personCtx("alice"), "local", "m"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWaitTeller(t *testing.T) {
	setVar(t, &waitShowAfter, 30*time.Millisecond)
	setVar(t, &waitUpdateEvery, 10*time.Millisecond)
	setVar(t, &waitLongAfter, 250*time.Millisecond)
	setVar(t, &waitPoll, 2*time.Millisecond)
	setVar(t, &waiterRecheck, 5*time.Millisecond)
	var mu sync.Mutex
	var told []WaitStatus
	teller := NewWaitTeller(func(s WaitStatus) { mu.Lock(); told = append(told, s); mu.Unlock() })
	got := func() []WaitStatus { mu.Lock(); defer mu.Unlock(); return slices.Clone(told) }

	over := teller.Waiting(WaitModel, nil)
	over()
	over()
	if len(got()) != 0 {
		t.Fatalf("a short wait was mentioned: %v", got())
	}

	b := newSlotBench(t, config.ProviderConfig{MaxConcurrent: 1})
	b.call(personCtx("owner"), "o1")
	b.call(personCtx("bob"), "b1")
	b.call(WithWaitTeller(personCtx("alice"), teller), "a1")
	b.until("first status", func() bool { return len(got()) == 1 })
	b.end("o1", "b1")
	b.until("place changed", func() bool { return len(got()) == 2 })
	b.until("long", func() bool { return len(got()) == 3 })
	b.end("b1", "a1")
	want := []WaitStatus{{Reason: WaitModel, Ahead: 1}, {Reason: WaitModel}, {Reason: WaitModel, Long: true}, {}}
	if !slices.Equal(got(), want) {
		t.Fatalf("told %+v, want %+v", got(), want)
	}
}

func TestQueueTimeout(t *testing.T) {
	// The clock stands still while a call waits, up to the allowance.
	ctx, cancel := WithQueueTimeout(context.Background(), 60*time.Millisecond, time.Hour)
	defer cancel()
	child, stop := context.WithCancel(ctx)
	defer stop()
	resume := pauseQueueClock(child)
	time.Sleep(120 * time.Millisecond)
	if child.Err() != nil {
		t.Fatal("ran out while waiting")
	}
	resume()
	if left, _ := timeLeft(child); left <= 0 || left > 60*time.Millisecond {
		t.Fatalf("left %s", left)
	}
	<-child.Done()
	if !errors.Is(child.Err(), context.DeadlineExceeded) {
		t.Fatal(child.Err())
	}

	// The allowance is a bound.
	ctx, cancel = WithQueueTimeout(context.Background(), 20*time.Millisecond, 40*time.Millisecond)
	defer cancel()
	start := time.Now()
	pauseQueueClock(ctx)
	<-ctx.Done()
	if d := time.Since(start); d < 55*time.Millisecond || d > time.Second {
		t.Fatalf("ended after %s", d)
	}

	// The parent still ends it, and says why.
	parent, end := context.WithCancel(context.Background())
	ctx, cancel = WithQueueTimeout(parent, time.Hour, 0)
	defer cancel()
	end()
	<-ctx.Done()
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatal(ctx.Err())
	}
}

func TestBoundBackground(t *testing.T) {
	p := &gateProvider{name: "local"}
	r, _ := throttleRouter(t, p, config.ProviderConfig{Name: "local", Model: "m", MaxConcurrent: 1})
	bg := WithBackground(context.Background())
	if n := r.boundBackground(bg, "local", "", 32000); n != backgroundMaxTokens {
		t.Error(n)
	}
	if n := r.boundBackground(bg, "local", "m", 500); n != 500 {
		t.Error(n)
	}
	if n := r.boundBackground(context.Background(), "local", "m", 32000); n != 32000 {
		t.Error(n)
	}
	if n := r.boundBackground(bg, "elsewhere", "m", 32000); n != 32000 {
		t.Error(n)
	}
}

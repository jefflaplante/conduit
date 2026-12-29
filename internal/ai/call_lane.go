package ai

import (
	"context"
	"fmt"
	"sync"
	"time"

	"conduit/internal/principal"
)

// Who a provider call is made for, what the waiting person is told, and the
// deadline that stands still while a call queues. provider_schedule.go
// decides the order.

type (
	backgroundKey struct{}
	waitTellerKey struct{}
	queueClockKey struct{}
	queueMeterKey struct{}
)

// WithBackground marks ctx's provider calls as work nobody is waiting for
// (scheduled jobs, heartbeats, wakes, summaries, reflection): on a provider
// with a limit they give way to people. Unmarked calls count as live.
func WithBackground(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundKey{}, true)
}

// WithLive marks ctx's provider calls as a person's, whatever an outer
// context said.
func WithLive(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundKey{}, false)
}

// IsBackground reports whether ctx's provider calls are background work.
func IsBackground(ctx context.Context) bool {
	b, _ := ctx.Value(backgroundKey{}).(bool)
	return b
}

// callerOf names whose call it is, for fairness between people.
func callerOf(ctx context.Context) string {
	p, _ := principal.From(ctx)
	return p.String()
}

// Reasons of a WaitStatus.
const (
	WaitModel    = "model"         // the model is busy with other calls of this gateway
	WaitOwnChat  = "own_chat"      // another conversation of the same person runs first
	WaitProvider = "provider_busy" // the model server refused for now; trying again
	WaitLoading  = "model_loading" // the model server said it is loading the model
)

// WaitStatus is what a waiting turn tells its person. The zero value means
// the wait is over.
type WaitStatus struct {
	Reason string
	// Ahead is how many calls go first (WaitModel only). It is a number
	// and nothing else: never whose calls they are.
	Ahead int
	// Long is set once the wait has lasted waitLongAfter.
	Long bool
}

// Text is the status in words; "" for the end of a wait.
func (s WaitStatus) Text() string {
	switch s.Reason {
	case WaitModel:
		switch s.Ahead {
		case 0:
			return "Waiting for the model: you're next"
		default:
			return fmt.Sprintf("Waiting for the model: %d ahead of you", s.Ahead)
		}
	case WaitOwnChat:
		return "Waiting for your other conversation to finish"
	case WaitProvider:
		return "The model server is busy; trying again"
	case WaitLoading:
		return "The model is still loading"
	}
	return ""
}

// Waiting tells the person of ctx's turn, if there is one, that it waits;
// see WaitTeller.Waiting.
func Waiting(ctx context.Context, reason string) (over func()) {
	return waitTellerFrom(ctx).Waiting(reason, nil)
}

// Package variables so tests can shrink them.
var (
	waitShowAfter   = 1500 * time.Millisecond // a shorter wait is never mentioned
	waitUpdateEvery = 2 * time.Second         // at most one update per interval
	waitLongAfter   = 30 * time.Second
	waitPoll        = 250 * time.Millisecond
)

// WaitTeller reports one turn's waits to its person: after a moment, when
// the place changes, when it gets long, and when it is over. One wait is
// shown at a time; a wait that starts during another is part of it.
type WaitTeller struct {
	tell func(WaitStatus)

	mu     sync.Mutex
	active bool
}

// NewWaitTeller returns a teller calling tell, one call at a time.
func NewWaitTeller(tell func(WaitStatus)) *WaitTeller { return &WaitTeller{tell: tell} }

// WithWaitTeller puts t on the turn's context; nil silences an outer one
// (a sub-agent does not speak in its parent's turn).
func WithWaitTeller(ctx context.Context, t *WaitTeller) context.Context {
	return context.WithValue(ctx, waitTellerKey{}, t)
}

func waitTellerFrom(ctx context.Context) *WaitTeller {
	t, _ := ctx.Value(waitTellerKey{}).(*WaitTeller)
	return t
}

// Waiting starts a wait. ahead (may be nil) is asked for the place while it
// lasts. The returned function ends it and returns once the person has been
// told, so nothing of the reply overtakes the end of the wait.
func (t *WaitTeller) Waiting(reason string, ahead func() int) (over func()) {
	if t == nil || t.tell == nil {
		return func() {}
	}
	t.mu.Lock()
	if t.active {
		t.mu.Unlock()
		return func() {}
	}
	t.active = true
	t.mu.Unlock()

	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		start := time.Now()
		tick := time.NewTicker(waitPoll)
		defer tick.Stop()
		var shown WaitStatus
		var last time.Time
		for {
			select {
			case <-stop:
				if shown.Reason != "" {
					t.tell(WaitStatus{})
				}
				return
			case <-tick.C:
			}
			waited := time.Since(start)
			if waited < waitShowAfter {
				continue
			}
			now := WaitStatus{Reason: reason, Long: waited >= waitLongAfter}
			if ahead != nil {
				now.Ahead = ahead()
			}
			if now == shown || (shown.Reason != "" && time.Since(last) < waitUpdateEvery) {
				continue
			}
			t.tell(now)
			shown, last = now, time.Now()
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(stop)
			<-done
			t.mu.Lock()
			t.active = false
			t.mu.Unlock()
		})
	}
}

// QueueMeter adds up the time a turn's provider calls waited for a slot.
type QueueMeter struct {
	mu    sync.Mutex
	total time.Duration
}

// WithQueueMeter returns ctx with a fresh meter.
func WithQueueMeter(ctx context.Context) (context.Context, *QueueMeter) {
	m := &QueueMeter{}
	return context.WithValue(ctx, queueMeterKey{}, m), m
}

// Total is the time waited so far.
func (m *QueueMeter) Total() time.Duration {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.total
}

func addQueueTime(ctx context.Context, d time.Duration) {
	if m, _ := ctx.Value(queueMeterKey{}).(*QueueMeter); m != nil {
		m.mu.Lock()
		m.total += d
		m.mu.Unlock()
	}
}

// queueClock is a context whose deadline stands still while one of its
// provider calls waits for a slot, for at most the allowance in all: time a
// call spends behind other people's calls is not time its work took.
type queueClock struct {
	context.Context
	done chan struct{}

	mu       sync.Mutex
	deadline time.Time
	timer    *time.Timer
	err      error
	left     time.Duration // allowance not used yet
	waits    int           // calls waiting now
	paused   time.Time     // when the first of them began
}

// How long work may wait for a slot on top of its own time limit.
const (
	LiveQueueAllowance       = 10 * time.Minute
	BackgroundQueueAllowance = 30 * time.Minute
)

// WithQueueTimeout is context.WithTimeout, except that time spent waiting
// for a provider slot does not count, up to allowance in all.
func WithQueueTimeout(parent context.Context, d, allowance time.Duration) (context.Context, context.CancelFunc) {
	c := &queueClock{Context: parent, done: make(chan struct{}), deadline: time.Now().Add(d), left: allowance}
	c.mu.Lock()
	c.timer = time.AfterFunc(d, c.expire)
	c.mu.Unlock()
	unhook := context.AfterFunc(parent, func() { c.end(parent.Err()) })
	return c, func() {
		unhook()
		c.end(context.Canceled)
	}
}

// Deadline is the current one: the parent's when that is earlier.
func (c *queueClock) Deadline() (time.Time, bool) {
	c.mu.Lock()
	d := c.deadline
	c.mu.Unlock()
	if p, ok := c.Context.Deadline(); ok && p.Before(d) {
		return p, true
	}
	return d, true
}

func (c *queueClock) Done() <-chan struct{} { return c.done }

func (c *queueClock) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Value also finds the clock itself, from any context derived from it.
func (c *queueClock) Value(key any) any {
	if _, ok := key.(queueClockKey); ok {
		return c
	}
	return c.Context.Value(key)
}

func (c *queueClock) end(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.endLocked(err)
}

func (c *queueClock) endLocked(err error) {
	if c.err != nil {
		return
	}
	c.err = err
	c.timer.Stop()
	close(c.done)
}

func (c *queueClock) expire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return
	}
	if rest := time.Until(c.deadline); rest > 0 { // moved meanwhile
		c.timer.Reset(rest)
		return
	}
	c.endLocked(context.DeadlineExceeded)
}

// pauseQueueClock stops ctx's clocks (a tool call's inside a turn's) for a
// wait; the result starts them again.
func pauseQueueClock(ctx context.Context) (resume func()) {
	c, _ := ctx.Value(queueClockKey{}).(*queueClock)
	if c == nil {
		return func() {}
	}
	outer := pauseQueueClock(c.Context) // first: an outer deadline must not end the inner wait
	inner := c.pause()
	return func() { inner(); outer() }
}

// queueAllowance is how much longer ctx's deadline can stand still.
func queueAllowance(ctx context.Context) time.Duration {
	c, _ := ctx.Value(queueClockKey{}).(*queueClock)
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.left
}

func (c *queueClock) pause() (resume func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.waits++; c.waits == 1 {
		c.paused = time.Now()
		c.moveLocked(c.left)
	}
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.waits--; c.waits > 0 {
			return
		}
		used := min(time.Since(c.paused), c.left)
		c.moveLocked(used - c.left)
		c.left -= used
	}
}

func (c *queueClock) moveLocked(by time.Duration) {
	if c.err != nil {
		return
	}
	c.deadline = c.deadline.Add(by)
	c.timer.Reset(max(time.Until(c.deadline), 0))
}

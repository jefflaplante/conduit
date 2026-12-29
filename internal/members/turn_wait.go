package members

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// A member runs one turn at a time, across all their sessions, so two
// turns cannot overrun a cap together. A turn that finds another one
// running waits for it, first come first served, instead of being refused.
const (
	// MaxTurnWaiters bounds the turns waiting per member; one more is
	// refused with ErrBusy.
	MaxTurnWaiters = 4
	// MaxTurnWait is how long the gateway lets a turn wait before it is
	// refused with ErrBusy.
	MaxTurnWait = 5 * time.Minute
	// turnWaitPoll is how often a waiting turn asks whether it may still
	// run: a disabled member and a draining gateway announce nothing.
	turnWaitPoll = 250 * time.Millisecond
)

// TurnWait says how a turn waits for the member's running one. The zero
// value does not wait.
type TurnWait struct {
	// Max bounds the wait; 0 refuses at once.
	Max time.Duration
	// Stop, when set, is polled while waiting; an error ends the wait and
	// is returned as it is.
	Stop func() error
	// Waiting, when set, is told once that the turn has to wait. No lock
	// is held.
	Waiting func()
}

// turnSlot is a member's running-turn slot; it exists while it is taken.
// waiters are the turns waiting for it, oldest first: closing a channel
// hands the slot to that turn. Guarded by Store.mu.
type turnSlot struct {
	waiters []chan struct{}
}

// takeSlot takes member id's running-turn slot, waiting for it as w
// allows. No lock is held during the wait, which ends early when ctx does,
// when w.Stop says so or when mayRun returns an error. waited reports
// whether the slot was not free at once. release is idempotent.
func (s *Store) takeSlot(ctx context.Context, id string, mayRun func() error, w TurnWait) (release func(), waited bool, err error) {
	var once sync.Once
	release = func() { once.Do(func() { s.passSlot(id) }) }

	s.mu.Lock()
	slot := s.usage.slots[id]
	if slot == nil {
		s.usage.slots[id] = &turnSlot{}
		s.mu.Unlock()
		return release, false, nil
	}
	if n := len(slot.waiters); w.Max <= 0 || n >= MaxTurnWaiters {
		s.mu.Unlock()
		if w.Max > 0 {
			return nil, false, fmt.Errorf("%w (%d messages are waiting already)", ErrBusy, n)
		}
		return nil, false, ErrBusy
	}
	mine := make(chan struct{})
	slot.waiters = append(slot.waiters, mine)
	s.mu.Unlock()

	if w.Waiting != nil {
		w.Waiting()
	}
	if err := awaitSlot(ctx, mine, mayRun, w); err != nil {
		if !s.leaveSlot(id, mine) {
			release() // handed over at the same moment: pass it on
		}
		return nil, true, err
	}
	return release, true, nil
}

func awaitSlot(ctx context.Context, mine <-chan struct{}, mayRun func() error, w TurnWait) error {
	limit := time.NewTimer(w.Max)
	defer limit.Stop()
	poll := time.NewTicker(turnWaitPoll)
	defer poll.Stop()
	stopped := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if w.Stop != nil {
			return w.Stop()
		}
		return nil
	}
	for {
		select {
		case <-mine:
			return stopped() // select picks at random when both are ready
		case <-ctx.Done():
			return ctx.Err()
		case <-limit.C:
			return ErrBusy
		case <-poll.C:
			if err := stopped(); err != nil {
				return err
			}
			if err := mayRun(); err != nil {
				return err
			}
		}
	}
}

// TurnWaiting reports whether a turn of member id waits for their running
// one. A refresh nobody asked for just now gives way to it.
func (s *Store) TurnWaiting(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot := s.usage.slots[id]
	return slot != nil && len(slot.waiters) > 0
}

// TurnRunning reports whether a turn of member id runs now.
func (s *Store) TurnRunning(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.usage.slots[id] != nil
}

// passSlot frees member id's slot, or hands it to the turn that has waited
// longest.
func (s *Store) passSlot(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot := s.usage.slots[id]
	if slot == nil {
		return
	}
	if len(slot.waiters) == 0 {
		delete(s.usage.slots, id)
		return
	}
	next := slot.waiters[0]
	slot.waiters = slot.waiters[1:]
	close(next)
}

// leaveSlot takes a waiting turn out of the queue; false means it was no
// longer waiting: the slot is its own.
func (s *Store) leaveSlot(id string, mine chan struct{}) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	slot := s.usage.slots[id]
	if slot == nil {
		return false
	}
	for i, c := range slot.waiters {
		if c == mine {
			slot.waiters = append(slot.waiters[:i:i], slot.waiters[i+1:]...)
			return true
		}
	}
	return false
}

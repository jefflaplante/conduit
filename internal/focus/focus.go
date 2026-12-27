// Package focus is the shared focus timer: one per person, kept in
// gateway.db so that every app of theirs shows the same one
// (docs/rich-client.md "Focus timer").
//
// The apps hold the rules (what a pause, a skip or five more minutes do)
// and work alone without a gateway. The gateway keeps the state they agreed
// on last, refuses a change made from an older one, and never starts or
// ends a phase itself: a run past its end counts as done wherever it is
// read (Finished).
package focus

import (
	"errors"
	"fmt"
	"time"
)

// Phases.
const (
	Focus      = "focus"
	ShortBreak = "short_break"
	LongBreak  = "long_break"
)

// States.
const (
	Ready   = "ready"
	Running = "running"
	Paused  = "paused"
	Done    = "done"
)

// Cycle: a long break follows every fourth completed focus.
const Cycle = 4

const (
	maxMinutes   = 180
	maxSpan      = 24 * time.Hour
	maxCompleted = 1000
	// clockSlack is how far past its span a run may end: the clocks of an
	// app and of the gateway differ a little.
	clockSlack = time.Minute
	dayLayout  = "2006-01-02"
)

// State is the timer. Times are milliseconds since 1970 on the gateway's
// clock, lengths are milliseconds.
type State struct {
	Phase string `json:"phase"`
	State string `json:"state"`
	// EndsAt is when a run ends, or when a finished one ended.
	EndsAt    int64 `json:"ends_at,omitempty"`
	Remaining int64 `json:"remaining_ms,omitempty"` // paused
	Length    int64 `json:"length_ms"`
	// Span is what the ring is full at.
	Span int64 `json:"span_ms"`
	// Completed focus sessions on Day (the person's own date).
	Completed int    `json:"completed"`
	Day       string `json:"day"`
	// Counted: this focus is in Completed already.
	Counted bool `json:"counted,omitempty"`

	FocusMin      int `json:"focus_min"`
	ShortBreakMin int `json:"short_break_min"`
	LongBreakMin  int `json:"long_break_min"`
}

// Validate refuses anything the apps would not send.
func (s State) Validate(now time.Time) error {
	switch s.Phase {
	case Focus, ShortBreak, LongBreak:
	default:
		return errors.New("unknown phase")
	}
	for _, m := range []int{s.FocusMin, s.ShortBreakMin, s.LongBreakMin} {
		if m < 1 || m > maxMinutes {
			return fmt.Errorf("a length must be 1 to %d minutes", maxMinutes)
		}
	}
	if s.Span <= 0 || s.Span > maxSpan.Milliseconds() || s.Length <= 0 || s.Length > maxSpan.Milliseconds() {
		return errors.New("length_ms and span_ms must be above 0 and at most a day")
	}
	if s.Completed < 0 || s.Completed > maxCompleted {
		return errors.New("completed is out of range")
	}
	day, err := time.Parse(dayLayout, s.Day)
	if err != nil {
		return errors.New("day must be YYYY-MM-DD")
	}
	// Any time zone's date, not a wrong clock's.
	if day.After(now.Add(48 * time.Hour)) {
		return errors.New("day is in the future")
	}
	latest := now.Add(clockSlack).UnixMilli()
	switch s.State {
	case Ready:
		if s.EndsAt != 0 || s.Remaining != 0 {
			return errors.New("a ready timer has no end")
		}
	case Running:
		if s.Remaining != 0 || s.EndsAt <= 0 || s.EndsAt > latest+s.Span {
			return errors.New("ends_at is out of range")
		}
	case Paused:
		if s.EndsAt != 0 || s.Remaining <= 0 || s.Remaining > s.Span {
			return errors.New("remaining_ms is out of range")
		}
	case Done:
		if s.Remaining != 0 || s.EndsAt <= 0 || s.EndsAt > latest {
			return errors.New("ends_at is out of range")
		}
	default:
		return errors.New("unknown state")
	}
	return nil
}

// Active: running, paused, or finished and not answered.
func (s State) Active() bool { return s.State != Ready }

// Finished is the state as it is at now: a run whose end has passed is
// done, and a focus is counted once.
func (s State) Finished(now time.Time) State {
	if s.State == Running && s.EndsAt <= now.UnixMilli() {
		return s.AtEnd()
	}
	return s
}

// AtEnd is a run as it will be at its end; any other state unchanged.
func (s State) AtEnd() State {
	if s.State != Running {
		return s
	}
	s.State = Done
	if s.Phase == Focus && !s.Counted {
		s.Completed++
		s.Counted = true
	}
	return s
}

// Next is the phase that follows.
func (s State) Next() string {
	switch {
	case s.Phase != Focus:
		return Focus
	case s.Counted && s.Completed > 0 && s.Completed%Cycle == 0:
		return LongBreak
	}
	return ShortBreak
}

// Session is where in the cycle this is, 1 to Cycle, or 0 before the first
// completed focus.
func (s State) Session() int {
	if s.Phase == Focus && !s.Counted {
		return s.Completed%Cycle + 1
	}
	if s.Completed == 0 {
		return 0
	}
	return (s.Completed-1)%Cycle + 1
}

// mergeCount keeps the larger count: the later day's, or of one day the
// higher. A count never goes down within a day, so two devices that were
// apart cannot lose a session.
func (s State) mergeCount(old State) State {
	if old.Day > s.Day || (old.Day == s.Day && old.Completed > s.Completed) {
		s.Day, s.Completed = old.Day, old.Completed
	}
	return s
}

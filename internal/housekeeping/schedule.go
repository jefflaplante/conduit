package housekeeping

import (
	"fmt"
	"strings"
	"time"
)

// Window is a daily wall-clock window [Start, End) in minutes past local
// midnight. End before Start spans midnight; Start == End is empty.
type Window struct {
	Start, End int
	Loc        *time.Location
	// Inside, when set, replaces the minute check (the gateway passes the
	// agent heartbeat's quiet-hours test so both agree on DST days).
	Inside func(time.Time) bool
}

// DefaultWindow is used when neither maintenance.scheduler.window nor
// quiet hours are configured.
const DefaultWindow = "02:00-05:00"

// ParseWindow parses "HH:MM-HH:MM".
func ParseWindow(s string, loc *time.Location) (Window, error) {
	if loc == nil {
		loc = time.Local
	}
	a, b, ok := strings.Cut(strings.TrimSpace(s), "-")
	if !ok {
		return Window{}, fmt.Errorf("window %q: want HH:MM-HH:MM", s)
	}
	start, err := parseHHMM(a)
	if err != nil {
		return Window{}, fmt.Errorf("window %q: %w", s, err)
	}
	end, err := parseHHMM(b)
	if err != nil {
		return Window{}, fmt.Errorf("window %q: %w", s, err)
	}
	if start == end {
		return Window{}, fmt.Errorf("window %q is empty", s)
	}
	return Window{Start: start, End: end, Loc: loc}, nil
}

func parseHHMM(s string) (int, error) {
	t, err := time.Parse("15:04", strings.TrimSpace(s))
	if err != nil {
		return 0, fmt.Errorf("%q is not HH:MM", s)
	}
	return t.Hour()*60 + t.Minute(), nil
}

// Contains reports whether t falls in the window.
func (w Window) Contains(t time.Time) bool {
	if w.Inside != nil {
		return w.Inside(t)
	}
	if w.Start == w.End {
		return false
	}
	loc := w.Loc
	if loc == nil {
		loc = time.Local
	}
	lt := t.In(loc)
	m := lt.Hour()*60 + lt.Minute()
	if w.Start < w.End {
		return m >= w.Start && m < w.End
	}
	return m >= w.Start || m < w.End
}

// String renders the window as HH:MM-HH:MM ("quiet hours" when it follows
// the agent heartbeat's).
func (w Window) String() string {
	if w.Inside != nil {
		return "quiet hours"
	}
	return fmt.Sprintf("%02d:%02d-%02d:%02d", w.Start/60, w.Start%60, w.End/60, w.End%60)
}

// Retry backoff after a failed run: 1 h, doubling per consecutive failure,
// never longer than the task's interval.
const (
	retryBase = time.Hour
	retryMax  = 7 * 24 * time.Hour
)

// Backoff returns how long to wait after the streak-th consecutive failure.
func Backoff(streak int, every time.Duration) time.Duration {
	if streak < 1 {
		return 0
	}
	d := retryBase
	for i := 1; i < streak && d < retryMax; i++ {
		d *= 2
	}
	if every > 0 && d > every {
		d = every
	}
	if d > retryMax {
		d = retryMax
	}
	return d
}

// TaskState is what the history says about one task, enough to decide
// whether it is due.
type TaskState struct {
	LastRun     *Run `json:"last_run,omitempty"`
	LastSuccess *Run `json:"last_success,omitempty"`
	// FailStreak counts consecutive failed runs ending with LastRun.
	FailStreak int `json:"fail_streak,omitempty"`
}

// NextDue returns when a task with spec s is next due. The zero time means
// now (never ran, or Every is 0). After a failure the next attempt waits
// for the backoff from that failure; otherwise the task is due Every after
// its last success. Skipped runs are not recorded as attempts, so a task
// cut off by the gate or the lease is due again at once.
func NextDue(s Spec, st TaskState) time.Time {
	if s.Every <= 0 {
		return time.Time{}
	}
	if st.FailStreak > 0 && st.LastRun != nil {
		return st.LastRun.Started.Add(Backoff(st.FailStreak, s.Every))
	}
	if st.LastSuccess != nil {
		return st.LastSuccess.Started.Add(s.Every)
	}
	return time.Time{}
}

// Due reports whether s is due at now.
func Due(s Spec, st TaskState, now time.Time) bool {
	if s.Policy == PolicyOff {
		return false
	}
	next := NextDue(s, st)
	return next.IsZero() || !now.Before(next)
}

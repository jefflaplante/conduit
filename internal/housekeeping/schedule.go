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
//
// On a day when the window's start does not exist on the wall clock (a
// spring-forward gap, e.g. 02:15 when clocks jump from 02:00 to 03:00), the
// window opens at the first valid minute after the gap and stays open for
// its usual length, so it is never skipped.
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
	in := false
	if w.Start < w.End {
		in = m >= w.Start && m < w.End
	} else {
		in = m >= w.Start || m < w.End
	}
	return in || w.inShiftedWindow(lt)
}

// length is the window's length in minutes.
func (w Window) length() int {
	if w.Start < w.End {
		return w.End - w.Start
	}
	return 24*60 - w.Start + w.End
}

// inShiftedWindow handles a start that falls in a DST gap on lt's date.
// time.Date then returns some instant near the gap (Go does not promise
// which side), so the window is placed at the gap's end: the first instant
// at or after that one whose offset differs from it.
func (w Window) inShiftedWindow(lt time.Time) bool {
	y, mo, d := lt.Date()
	near := time.Date(y, mo, d, w.Start/60, w.Start%60, 0, 0, lt.Location())
	if near.Hour()*60+near.Minute() == w.Start {
		return false // the start exists today: the plain check decides
	}
	_, off := near.Zone()
	start := time.Time{}
	for i := 1; i <= 240; i++ { // gaps are at most a few hours
		c := near.Add(time.Duration(i) * time.Minute)
		if _, o := c.Zone(); o != off {
			start = c
			break
		}
	}
	for i := 1; start.IsZero() && i <= 240; i++ {
		// near was placed after the gap: walk back to its first minute.
		if _, o := near.Add(-time.Duration(i) * time.Minute).Zone(); o != off {
			start = near.Add(-time.Duration(i-1) * time.Minute)
		}
	}
	if start.IsZero() {
		start = near
	}
	end := start.Add(time.Duration(w.length()) * time.Minute)
	return !lt.Before(start) && lt.Before(end)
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

// Tolerance is how early a task may run before its nominal due time:
// min(every/8, 2h). A nightly run starts at a slightly different minute each
// night (timer jitter, how long the tasks before it took); without the
// tolerance a daily task that ran at 03:07 would not be due at 03:02 the
// next night and would skip a day.
func Tolerance(every time.Duration) time.Duration {
	t := every / 8
	if t > 2*time.Hour {
		t = 2 * time.Hour
	}
	return t
}

// NextDue returns when a task with spec s is next due. The zero time means
// now (never ran, or Every is 0). After a failure the next attempt waits
// for the backoff from that failure; otherwise the task is due Every (less
// the Tolerance) after its last success. Skipped runs are not recorded as
// attempts, so a task cut off by the gate or the lease is due again at once.
func NextDue(s Spec, st TaskState) time.Time {
	if s.Every <= 0 {
		return time.Time{}
	}
	if st.FailStreak > 0 && st.LastRun != nil {
		return st.LastRun.Started.Add(Backoff(st.FailStreak, s.Every))
	}
	if st.LastSuccess != nil {
		return st.LastSuccess.Started.Add(s.Every - Tolerance(s.Every))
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

package focus

import (
	"testing"
	"time"
)

var now = time.Date(2026, 1, 6, 15, 0, 0, 0, time.UTC)

func ready() State {
	return State{Phase: Focus, State: Ready, Length: 1_500_000, Span: 1_500_000, Day: "2026-01-06",
		FocusMin: 25, ShortBreakMin: 5, LongBreakMin: 15}
}

func running(left time.Duration) State {
	s := ready()
	s.State, s.EndsAt = Running, now.Add(left).UnixMilli()
	return s
}

func TestValidate(t *testing.T) {
	paused := ready()
	paused.State, paused.Remaining = Paused, 60_000
	done := ready()
	done.State, done.EndsAt = Done, now.UnixMilli()
	for name, s := range map[string]State{"ready": ready(), "running": running(25 * time.Minute), "ended": running(-time.Hour),
		"paused": paused, "done": done} {
		if err := s.Validate(now); err != nil {
			t.Errorf("%s refused: %v", name, err)
		}
	}
	bad := map[string]func(*State){
		"phase":          func(s *State) { s.Phase = "nap" },
		"state":          func(s *State) { s.State = "" },
		"length 0":       func(s *State) { s.FocusMin = 0 },
		"length 181":     func(s *State) { s.LongBreakMin = 181 },
		"span":           func(s *State) { s.Span = (25 * time.Hour).Milliseconds() },
		"no span":        func(s *State) { s.Span = 0 },
		"completed":      func(s *State) { s.Completed = -1 },
		"day":            func(s *State) { s.Day = "today" },
		"day ahead":      func(s *State) { s.Day = "2026-01-10" },
		"ready with end": func(s *State) { s.EndsAt = 1 },
		"end past span":  func(s *State) { *s = running(27 * time.Minute) },
		"no end":         func(s *State) { s.State = Running },
		"paused empty":   func(s *State) { s.State = Paused },
		"paused over":    func(s *State) { s.State, s.Remaining = Paused, s.Span+1 },
		"done ahead":     func(s *State) { s.State, s.EndsAt = Done, now.Add(time.Hour).UnixMilli() },
	}
	for name, change := range bad {
		s := ready()
		change(&s)
		if s.Validate(now) == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// The same answers as the app's FocusTimer.
func TestARunPastItsEndIsDoneAndCountsOnce(t *testing.T) {
	s := running(-time.Minute)
	s.Completed = 3
	d := s.Finished(now)
	if d.State != Done || d.Completed != 4 || !d.Counted || d.Next() != LongBreak || d.Session() != 4 {
		t.Fatalf("%+v next %s session %d", d, d.Next(), d.Session())
	}
	// Five minutes more of it are not a session of their own.
	d.State = Running
	if again := d.Finished(now); again.Completed != 4 {
		t.Fatalf("counted twice: %+v", again)
	}
	if r := running(time.Minute); r.Finished(now) != r {
		t.Fatal("ended early")
	}
	b := running(-time.Minute)
	b.Phase = ShortBreak
	if d := b.Finished(now); d.Completed != 0 || d.Next() != Focus || d.Session() != 0 {
		t.Fatalf("break: %+v", d)
	}
}

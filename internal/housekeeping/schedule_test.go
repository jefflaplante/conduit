package housekeeping

import (
	"testing"
	"time"
)

func TestParseWindow(t *testing.T) {
	loc := time.FixedZone("X", -8*3600)
	w, err := ParseWindow("02:00-05:00", loc)
	if err != nil {
		t.Fatal(err)
	}
	at := func(h, m int) time.Time { return time.Date(2026, 1, 1, h, m, 0, 0, loc) }
	for _, c := range []struct {
		h, m int
		in   bool
	}{{1, 59, false}, {2, 0, true}, {4, 59, true}, {5, 0, false}, {14, 0, false}} {
		if got := w.Contains(at(c.h, c.m)); got != c.in {
			t.Errorf("%02d:%02d in = %v, want %v", c.h, c.m, got, c.in)
		}
	}
	// The window is judged on the configured zone's wall clock.
	if !w.Contains(time.Date(2026, 1, 1, 11, 0, 0, 0, time.UTC)) { // 03:00 at -8
		t.Error("UTC instant not converted to the window's zone")
	}

	night, err := ParseWindow("23:30-01:00", loc)
	if err != nil {
		t.Fatal(err)
	}
	if !night.Contains(at(23, 45)) || !night.Contains(at(0, 30)) || night.Contains(at(1, 0)) || night.Contains(at(12, 0)) {
		t.Error("window across midnight")
	}
	if night.String() != "23:30-01:00" {
		t.Errorf("String = %s", night.String())
	}
	for _, bad := range []string{"", "2-5", "02:00", "02:00-02:00", "25:00-03:00"} {
		if _, err := ParseWindow(bad, loc); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	quiet := Window{Inside: func(time.Time) bool { return true }}
	if !quiet.Contains(at(12, 0)) || quiet.String() != "quiet hours" {
		t.Error("Inside override")
	}
}

func TestBackoff(t *testing.T) {
	for _, c := range []struct {
		streak int
		every  time.Duration
		want   time.Duration
	}{
		{0, 24 * time.Hour, 0},
		{1, 24 * time.Hour, time.Hour},
		{2, 24 * time.Hour, 2 * time.Hour},
		{4, 24 * time.Hour, 8 * time.Hour},
		{6, 24 * time.Hour, 24 * time.Hour}, // capped at the interval
		{40, 0, 7 * 24 * time.Hour},         // capped overall, no overflow
	} {
		if got := Backoff(c.streak, c.every); got != c.want {
			t.Errorf("Backoff(%d, %v) = %v, want %v", c.streak, c.every, got, c.want)
		}
	}
}

func TestDue(t *testing.T) {
	now := time.Date(2026, 3, 1, 3, 0, 0, 0, time.UTC)
	s := Spec{Name: "t_task", Every: 24 * time.Hour, Policy: PolicyOn}
	run := func(ago time.Duration, out Outcome) *Run {
		return &Run{Task: "t_task", Started: now.Add(-ago), Finished: now.Add(-ago), Outcome: out}
	}
	cases := []struct {
		name string
		st   TaskState
		want bool
	}{
		{"never ran", TaskState{}, true},
		{"ran 2h ago", TaskState{LastRun: run(2*time.Hour, OutcomeOK), LastSuccess: run(2*time.Hour, OutcomeOK)}, false},
		{"ran 25h ago", TaskState{LastRun: run(25*time.Hour, OutcomeOK), LastSuccess: run(25*time.Hour, OutcomeOK)}, true},
		// Failed 30 min ago after an old success: wait for the backoff,
		// not "success was long ago, run again now".
		{"failed recently", TaskState{LastRun: run(30*time.Minute, OutcomeFailed), LastSuccess: run(72*time.Hour, OutcomeOK), FailStreak: 1}, false},
		{"failed, backoff over", TaskState{LastRun: run(61*time.Minute, OutcomeFailed), FailStreak: 1}, true},
		{"failed twice, 1.5h", TaskState{LastRun: run(90*time.Minute, OutcomeFailed), FailStreak: 2}, false},
	}
	for _, c := range cases {
		if got := Due(s, c.st, now); got != c.want {
			t.Errorf("%s: due = %v, want %v", c.name, got, c.want)
		}
	}
	if Due(Spec{Name: "o", Policy: PolicyOff}, TaskState{}, now) {
		t.Error("off task due")
	}
	if !Due(Spec{Name: "e", Policy: PolicyOn}, TaskState{LastSuccess: run(time.Minute, OutcomeOK)}, now) {
		t.Error("Every 0 must always be due")
	}
}

func TestFoldStates(t *testing.T) {
	t0 := time.Unix(1000, 0)
	// Newest first, as the history returns them.
	runs := []Run{
		{ID: 6, Task: "a", Outcome: OutcomeSkipped, Started: t0.Add(6)},
		{ID: 5, Task: "a", Outcome: OutcomeFailed, Started: t0.Add(5)},
		{ID: 4, Task: "a", Outcome: OutcomeOK, Started: t0.Add(4), DryRun: true},
		{ID: 3, Task: "a", Outcome: OutcomeFailed, Started: t0.Add(3)},
		{ID: 2, Task: "a", Outcome: OutcomeOK, Started: t0.Add(2)},
		{ID: 1, Task: "a", Outcome: OutcomeFailed, Started: t0.Add(1)},
		{ID: 7, Task: "b", Outcome: OutcomeOK, Started: t0.Add(7)},
	}
	st := FoldStates(runs)
	a := st["a"]
	if a.LastRun == nil || a.LastRun.ID != 5 || a.LastSuccess == nil || a.LastSuccess.ID != 2 || a.FailStreak != 2 {
		t.Fatalf("a = last %v success %v streak %d", a.LastRun, a.LastSuccess, a.FailStreak)
	}
	if b := st["b"]; b.FailStreak != 0 || b.LastSuccess == nil || b.LastSuccess.ID != 7 {
		t.Fatalf("b = %+v", b)
	}
}

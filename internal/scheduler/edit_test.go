package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"
)

func startedScheduler(t *testing.T, exec JobExecutor) *Scheduler {
	t.Helper()
	if exec == nil {
		exec = func(context.Context, *Job) error { return nil }
	}
	s := New(t.TempDir(), exec, WithLocation(time.UTC))
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	return s
}

func ptr[T any](v T) *T { return &v }

func addJob(t *testing.T, s *Scheduler, j Job) *Job {
	t.Helper()
	if j.ID == "" {
		j.ID = "a"
	}
	if j.Type == "" {
		j.Type = JobTypeGo
	}
	if j.Schedule == "" {
		j.Schedule = "0 7 * * *"
	}
	if err := s.AddJob(&j); err != nil {
		t.Fatal(err)
	}
	return s.state(t, j.ID).Job
}

func (s *Scheduler) state(t *testing.T, id string) JobState {
	t.Helper()
	for _, j := range s.States() {
		if j.ID == id {
			return j
		}
	}
	t.Fatalf("no job %s", id)
	return JobState{}
}

func TestUpdateJobKeepsHistory(t *testing.T) {
	s := startedScheduler(t, nil)
	j := addJob(t, s, Job{Name: "Job A", Command: "look", Enabled: true})
	if err := s.RunNow("a"); err != nil {
		t.Fatal(err)
	}
	if err := s.WaitIdle(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := s.UpdateJob("a", j.Rev(), JobChange{Schedule: ptr("*/15 * * * *"), Model: ptr("small")})
	if err != nil {
		t.Fatal(err)
	}
	if got.RunCount != 1 || got.LastRun == nil || got.Schedule != "0 */15 * * * *" || got.Model != "small" || got.Command != "look" {
		t.Errorf("%+v", got)
	}
	if got.NextRun == nil || time.Until(*got.NextRun) > 15*time.Minute {
		t.Errorf("next run %v", got.NextRun)
	}
	if n := len(s.cron.Entries()); n != 1 {
		t.Errorf("%d cron entries, want the new one only", n)
	}
	// It is in the file, too.
	again := New("", nil)
	again.jobsFile = s.jobsFile
	if err := again.loadJobs(); err != nil || again.jobs["a"].Model != "small" || again.jobs["a"].RunCount != 1 {
		t.Errorf("saved %+v, %v", again.jobs["a"], err)
	}
}

func TestUpdateJobRefusals(t *testing.T) {
	s := startedScheduler(t, nil)
	j := addJob(t, s, Job{Name: "Job A", Enabled: true})
	for name, c := range map[string]struct {
		id, rev string
		ch      JobChange
		want    error
	}{
		"gone":    {"b", "", JobChange{}, ErrNoJob},
		"stale":   {"a", "123", JobChange{Name: ptr("x")}, ErrJobChanged},
		"invalid": {"a", "", JobChange{Schedule: ptr("61 * * * *")}, nil},
		"never":   {"a", "", JobChange{Schedule: ptr("0 0 31 2 *")}, nil},
		"newline": {"a", "", JobChange{Name: ptr("a\nb")}, nil},
	} {
		if _, err := s.UpdateJob(c.id, c.rev, c.ch); err == nil || (c.want != nil && !errors.Is(err, c.want)) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if got := s.state(t, "a"); got.Rev() != j.Rev() || len(s.cron.Entries()) != 1 {
		t.Errorf("a refused change left %+v", got.Job)
	}
	if err := s.RemoveJobIf("a", "123"); !errors.Is(err, ErrJobChanged) {
		t.Error(err)
	}
	if err := s.RemoveJobIf("a", j.Rev()); err != nil {
		t.Error(err)
	}
}

func TestUpdateJobPause(t *testing.T) {
	s := startedScheduler(t, nil)
	addJob(t, s, Job{Enabled: true})
	if j, err := s.UpdateJob("a", "", JobChange{Enabled: ptr(false)}); err != nil || j.Enabled || j.NextRun != nil || len(s.cron.Entries()) != 0 {
		t.Errorf("paused: %+v %v", j, err)
	}
	// A paused job is rescheduled without starting.
	if j, err := s.UpdateJob("a", "", JobChange{Schedule: ptr("0 9 * * *")}); err != nil || len(s.cron.Entries()) != 0 {
		t.Errorf("%+v %v", j, err)
	}
	if j, err := s.UpdateJob("a", "", JobChange{Enabled: ptr(true)}); err != nil || j.NextRun == nil || j.NextRun.Hour() != 9 {
		t.Errorf("resumed: %+v %v", j, err)
	}
}

func TestAddJobSwitchedOff(t *testing.T) {
	s := startedScheduler(t, nil)
	addJob(t, s, Job{Enabled: false})
	if n := len(s.cron.Entries()); n != 0 {
		t.Errorf("a job added switched off has %d cron entries", n)
	}
	if err := s.EnableJob("a"); err != nil || len(s.cron.Entries()) != 1 {
		t.Errorf("enable: %v", err)
	}
}

func TestStoppedRunIsNoFailure(t *testing.T) {
	fail := errors.New("no answer")
	next := fail
	s := startedScheduler(t, func(context.Context, *Job) error { return next })
	addJob(t, s, Job{Enabled: true})
	run := func() {
		if err := s.RunNow("a"); err != nil {
			t.Fatal(err)
		}
		if err := s.WaitIdle(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	run()
	next = errors.Join(ErrRunStopped, context.Canceled)
	run()
	if j := s.state(t, "a"); j.ConsecutiveFailures() != 1 || j.LastError != "no answer" || j.RunCount != 2 {
		t.Errorf("%+v", j.Job)
	}
}

func TestRescheduleWhileRunning(t *testing.T) {
	in, out := make(chan bool), make(chan bool)
	s := startedScheduler(t, func(context.Context, *Job) error { in <- true; <-out; return nil })
	addJob(t, s, Job{ID: "a", Enabled: true})
	addJob(t, s, Job{ID: "once", Enabled: true, OneShot: true})
	for _, id := range []string{"a", "once"} {
		if err := s.RunNow(id); err != nil {
			t.Fatal(err)
		}
		<-in
	}
	if _, err := s.UpdateJob("a", "", JobChange{Schedule: ptr("0 9 * * *")}); err != nil {
		t.Error(err)
	}
	if _, err := s.UpdateJob("once", "", JobChange{Schedule: ptr("0 9 * * *")}); err == nil {
		t.Error("a one-time job about to go was rescheduled")
	}
	out <- true
	out <- true
	if err := s.WaitIdle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if j := s.state(t, "a"); j.NextRun == nil || j.NextRun.Hour() != 9 || j.Running {
		t.Errorf("%+v", j.Job)
	}
}

func TestParseWords(t *testing.T) {
	now := time.Date(2027, 1, 1, 18, 42, 7, 0, time.UTC)
	for text, want := range map[string]string{
		"every 15 min": "*/15 * * * *", "15m": "*/15 * * * *", "every 2 hours": "0 */2 * * *", "Hourly": "0 * * * *",
		"daily 7:30": "30 7 * * *", "every day at 7:30 pm": "30 19 * * *", "weekdays 7am": "0 7 * * 1-5", "weekends 10:05": "5 10 * * 0,6",
		"mon, thu 18:00": "0 18 * * 1,4", "every monday at 9:00": "0 9 * * 1", "monthly 1 9:00": "0 9 1 * *", "monthly on the 2nd 9:00": "0 9 2 * *",
		"5 4 * * *": "5 4 * * *", "0 5 4 * * *": "0 5 4 * * *", "CRON_TZ=Europe/Paris 5 4 * * *": "CRON_TZ=Europe/Paris 5 4 * * *",
		"every 7 min": "", "every 5 hours": "", "daily": "", "daily 25:00": "", "": "", "tomorrow 9:00": "", "monster 9:00": "", "61 * * * *": "", "7": "",
	} {
		got, err := ParseWords(text, &Job{Type: JobTypeGo, Schedule: "0 1 * * *"}, now)
		if got != want && (want != "" || err == nil) {
			t.Errorf("%q = %q, %v; want %q", text, got, err, want)
		}
	}
	zoned := &Job{Type: JobTypeGo, Schedule: "CRON_TZ=Europe/Paris 0 1 * * *"}
	if got, err := ParseWords("daily 7:30", zoned, now); got != "CRON_TZ=Europe/Paris 30 7 * * *" {
		t.Errorf("zone lost: %q %v", got, err)
	}
	for text, want := range map[string]string{
		"in 20 min": "3 19 1 1 *", "18:30": "30 18 2 1 *", "19:00": "0 19 1 1 *", "tomorrow 9:00": "0 9 2 1 *", "2027-03-04 at 9pm": "0 21 4 3 *",
		"today 9:00": "", "2026-12-31 9:00": "", "2028-06-01 9:00": "", "daily 9:00": "",
	} {
		got, err := ParseWords(text, &Job{Type: JobTypeGo, OneShot: true, Schedule: "0 1 1 1 *"}, now)
		if got != want && (want != "" || err == nil) {
			t.Errorf("once %q = %q, %v; want %q", text, got, err, want)
		}
	}
}

func TestWords(t *testing.T) {
	now := time.Now()
	for expr, want := range map[string]string{
		"0 */15 * * * *": "every 15 min", "3,18,33,48 * * * *": "every 15 min", "*/7 * * * *": "*/7 * * * *", "0 * * * *": "hourly", "7 * * * *": "hourly at :07",
		"5 */6 * * *": "every 6 hours at :05", "0 30 7 * * *": "daily 7:30", "0 7 * * 1-5": "weekdays 7:00", "0 7 * * MON,THU": "mon,thu 7:00", "0 9 1 * *": "monthly 1 9:00",
		"CRON_TZ=Europe/Paris 0 7 * * *": "daily 7:00 Europe/Paris", "0 9 1 1 *": "0 9 1 1 *", "30 0 7 * * *": "30 0 7 * * *",
	} {
		j := &Job{Type: JobTypeGo, Schedule: expr}
		if got := j.Words(); got != want {
			t.Errorf("%q = %q, want %q", expr, got, want)
		}
		// What a field starts with, saved untouched, changes nothing.
		back, err := ParseWords(j.EditText(now), j, now)
		if err != nil {
			t.Errorf("%q: %v", j.EditText(now), err)
			continue
		}
		a, _ := normalizeSchedule(back, j.Type)
		if b, _ := normalizeSchedule(expr, j.Type); a != b {
			t.Errorf("%q edits as %q, which is %q", expr, j.EditText(now), a)
		}
	}
	if got := (&Job{Type: JobTypeGo, OneShot: true, Schedule: "30 18 2 1 *"}).Words(); got != "once, Jan 2 18:30" {
		t.Error(got)
	}
}

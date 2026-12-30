package scheduler

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func failScheduler(t *testing.T, run JobExecutor, more ...Option) (*Scheduler, string) {
	t.Helper()
	dir := t.TempDir()
	s := New(dir, run, append([]Option{WithFailures(filepath.Join(dir, "data", "cron-failures.json"))}, more...)...)
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Stop)
	return s, dir
}

func runAndWait(t *testing.T, s *Scheduler, id string) {
	t.Helper()
	if err := s.RunNow(id); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s)
}

func waitIdle(t *testing.T, s *Scheduler) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestFailuresOpenResolveAndReturn(t *testing.T) {
	var fail atomic.Value
	fail.Store("")
	n := 0
	run := func(context.Context, *Job) error {
		n++
		if e := fail.Load().(string); e != "" {
			return fmt.Errorf(e, n)
		}
		return nil
	}
	s, dir := failScheduler(t, run)
	if err := s.AddJob(&Job{ID: "a", Name: "Job A", Schedule: "0 7 * * *", Type: JobTypeGo, Command: "x", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	fail.Store("dial tcp 192.0.2.%d:80: connection refused")
	runAndWait(t, s, "a")
	runAndWait(t, s, "a")
	fs := s.Failures()
	if len(fs) != 1 || fs[0].Count != 2 || fs[0].State != FailureOpen || fs[0].Cause != CauseNetwork || len(fs[0].Runs) != 2 || fs[0].Job != nil {
		t.Fatalf("one fault must be one entry: %+v", fs)
	}
	rev := fs[0].Rev()
	note := " the switch was off "
	f, err := s.SetFailure(fs[0].ID, rev, FailureChange{State: FailureSeen, Note: &note})
	if err != nil || f.State != FailureSeen || f.Note != "the switch was off" {
		t.Fatalf("%+v %v", f, err)
	}
	if _, err := s.SetFailure(f.ID, rev, FailureChange{State: FailureResolved}); !errors.Is(err, ErrFailureChanged) {
		t.Errorf("an old rev was accepted: %v", err)
	}
	runAndWait(t, s, "a")
	if got := s.Failures()[0]; got.State != FailureSeen || got.Count != 3 {
		t.Errorf("a failure that is known stays known: %+v", got)
	}
	fail.Store("the model gave no answer %d")
	runAndWait(t, s, "a")
	if fs = s.Failures(); len(fs) != 2 || fs[0].Cause != CauseOther || fs[0].State != FailureOpen {
		t.Fatalf("another fault is another entry: %+v", fs)
	}
	fail.Store("")
	runAndWait(t, s, "a")
	for _, f := range s.Failures() {
		if f.State != FailureResolved || f.By != ByRun {
			t.Errorf("a good run resolves: %+v", f)
		}
	}
	fail.Store("the model gave no answer %d")
	runAndWait(t, s, "a")
	if got := s.Failures()[0]; got.State != FailureOpen || got.Reopened != 1 || got.Count != 2 {
		t.Errorf("it does not come back: %+v", got)
	}

	// Another start reads them.
	again := New(dir, run, WithFailures(filepath.Join(dir, "data", "cron-failures.json")))
	again.openFailures()
	if got := again.Failures(); len(got) != 2 || got[0].Count != 2 {
		t.Errorf("after a restart: %+v", got)
	}
	if err := s.RemoveJob("a"); err != nil {
		t.Fatal(err)
	}
	if got := s.Failures()[0]; got.State != FailureResolved || got.By != ByRemoval {
		t.Errorf("a removed job's failure is open: %+v", got)
	}
}

func TestRetryPutsAOnceJobBack(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	ran := make(chan string, 4)
	s, _ := failScheduler(t, func(_ context.Context, j *Job) error {
		ran <- j.Command
		if fail.Load() {
			return errors.New("429 rate limit")
		}
		return nil
	})
	if err := s.AddJob(&Job{ID: "once", Name: "Call Rex", Schedule: "0 9 4 3 *", Type: JobTypeGo, Command: "Remind me", Enabled: true, OneShot: true}); err != nil {
		t.Fatal(err)
	}
	runAndWait(t, s, "once")
	<-ran
	if _, err := s.GetJob("once"); err == nil {
		t.Fatal("the job is still there")
	}
	f := s.Failures()[0]
	if f.Cause != CauseLimit || f.Job == nil || f.State != FailureOpen {
		t.Fatalf("%+v", f)
	}
	fail.Store(false)
	if err := s.RetryFailure(f.ID); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s)
	if got := <-ran; got != "Remind me" {
		t.Errorf("ran %q", got)
	}
	if got := s.Failures()[0]; got.State != FailureResolved || got.By != ByRun {
		t.Errorf("%+v", got)
	}
	if _, err := s.GetJob("once"); err == nil {
		t.Error("the retried job stays")
	}
}

func TestFailuresAreTakenOverFromTheLog(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "cron-log.jsonl")
	day := func(n int) string { return time.Now().AddDate(0, 0, -n).UTC().Format(time.RFC3339) }
	lines := []string{
		`{"ts":"` + day(40) + `","job":"Job A","job_id":"a","status":"error","error":"long ago","source":"scheduler"}`,
		`{"ts":"` + day(2) + `","job":"Job A","job_id":"a","status":"error","error":"dial tcp: connection refused","duration_s":2,"source":"scheduler"}`,
		`{"ts":"` + day(1) + `","job":"Job A","job_id":"a","status":"error","error":"dial tcp: connection refused","source":"scheduler"}`,
		`{"ts":"` + day(1) + `","job":"Gone","job_id":"b","status":"interrupted","error":"stopped","source":"scheduler"}`,
		`{"ts":"` + day(1) + `","job":"written by a prompt","status":"error","error":"x"}`,
		`not json`,
	}
	if err := os.WriteFile(logFile, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	jobs := `[{"id":"a","name":"Job A","schedule":"0 0 7 * * *","type":"go","command":"x","enabled":true,"failure_streak":{"count":2,"since":"2027-01-01T00:00:00Z"}}]`
	if err := os.WriteFile(filepath.Join(dir, "cron_jobs.json"), []byte(jobs), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(dir, nil, WithFailureLog(logFile), WithFailures(filepath.Join(dir, "f.json")))
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	fs := s.Failures()
	if len(fs) != 2 || fs[0].JobID != "a" || fs[0].Count != 2 || fs[0].State != FailureOpen || fs[1].State != FailureResolved || fs[1].By != ByAge || fs[1].Cause != CauseInterrupted {
		t.Fatalf("%+v", fs)
	}
}

func TestFailuresAreBounded(t *testing.T) {
	b := &failureBook{path: filepath.Join(t.TempDir(), "f.json")}
	now := time.Now()
	old := &Job{ID: "old", Type: JobTypeGo}
	b.add(old, CauseOther, "x", now.Add(-60*24*time.Hour), 0)
	b.settle("old", ByRun, now.Add(-59*24*time.Hour))
	for i := range maxFailures + 20 {
		b.add(&Job{ID: fmt.Sprint(i)}, CauseOther, strings.Repeat("é", 5000), now.Add(time.Duration(i)*time.Second), 0)
	}
	if len(b.list) != maxFailures || b.list[0].JobID != fmt.Sprint(maxFailures+19) || len(b.list[0].Error) > maxLoggedErrorLen+4 {
		t.Errorf("%d entries, the first %s", len(b.list), b.list[0].JobID)
	}
	for _, f := range b.list {
		if f.JobID == "old" {
			t.Error("a long resolved entry stays")
		}
	}
	// A file that is not JSON is put aside, not written over.
	if err := os.WriteFile(b.path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &failureBook{path: b.path}
	c.load()
	c.add(old, CauseOther, "x", now, 0)
	if raw, _ := os.ReadFile(b.path + ".bad"); string(raw) != "{" || len(c.list) != 1 {
		t.Errorf("bad file: %q, %d", raw, len(c.list))
	}
}

func TestCauses(t *testing.T) {
	for text, want := range map[string]string{
		"AI execution failed: context deadline exceeded":                                   CauseTimeout,
		"AI execution failed: anthropic: 401 authentication_error: invalid x-api-key":      CauseSignIn,
		"API error 529: overloaded":                                                        CauseLimit,
		"no provider is known for the model \"x\"":                                         CauseModel,
		"model glm-9 not found":                                                            CauseModel,
		"prompt is too long: 210000 tokens":                                                CauseTooLong,
		"Post \"http://192.0.2.1/v1\": dial tcp 192.0.2.1:80: connect: connection refused": CauseNetwork,
		"something else": CauseOther,
	} {
		if got := causeOf(errors.New(text)); got != want {
			t.Errorf("%q: %s, want %s", text, got, want)
		}
	}
	for err, want := range map[error]string{
		&ScriptError{127, "sh: x: not found"}: CauseExit, errMissed: CauseMissed, fmt.Errorf("%w: offline", ErrNotDelivered): CauseDelivery,
	} {
		if got := causeOf(err); got != want || (Failure{Cause: got, Error: err.Error()}).CauseHint() == "" {
			t.Errorf("%v: %s", err, got)
		}
	}
	if h := (Failure{Cause: CauseExit, Error: "exit status 127: x"}).CauseHint(); !strings.Contains(h, "PATH") {
		t.Error(h)
	}
}

// cronRun runs the one line of the table as cron does.
func cronRun(t *testing.T, tab, shell string) (out string, status int) {
	t.Helper()
	raw, err := os.ReadFile(tab)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(raw))
	f := strings.SplitN(line, " ", 6)
	cmd := exec.Command(shell, "-c", strings.ReplaceAll(f[5], `\%`, "%"))
	b, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		status = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(b), status
}

func TestCronScriptsReport(t *testing.T) {
	for _, shell := range []string{"sh", "bash"} {
		if _, err := exec.LookPath(shell); err != nil {
			continue
		}
		t.Run(shell, func(t *testing.T) {
			tab := fakeCrontab(t, "")
			dir := filepath.Join(t.TempDir(), "with space", "runs")
			s, _ := failScheduler(t, nil, WithRunReports(dir))
			set := func(command string) {
				t.Helper()
				if err := s.AddJob(&Job{ID: "s1", Name: "Script", Schedule: "30 3 * * *", Type: JobTypeSystem, Command: command, Enabled: true}); err != nil {
					t.Fatal(err)
				}
			}
			state := func() *Job {
				s.collectRuns(time.Now())
				for _, j := range s.States() {
					if j.ID == "s1" {
						return j.Job
					}
				}
				t.Fatal("no job")
				return nil
			}
			set("echo out; echo oops >&2; exit 3 # a comment's quote")
			if !s.Reports("s1") {
				t.Fatal("the line does not report")
			}
			out, code := cronRun(t, tab, shell)
			if code != 3 || !strings.Contains(out, "out") || !strings.Contains(out, "oops") {
				t.Errorf("the command's own output and status changed: %d %q", code, out)
			}
			j := state()
			fs := s.Failures()
			if len(fs) != 1 || fs[0].Error != "exit status 3: oops" || fs[0].Cause != CauseExit || j.RunCount != 1 || j.LastRun == nil || j.ConsecutiveFailures() != 1 {
				t.Fatalf("%+v %+v", fs, j)
			}
			cronRun(t, tab, shell)
			state()
			if fs = s.Failures(); fs[0].Count != 2 {
				t.Errorf("counted %d", fs[0].Count)
			}
			if left, _ := os.ReadDir(dir); len(left) != 0 {
				t.Errorf("%d files stay", len(left))
			}
			if err := s.RetryFailure(fs[0].ID); err == nil {
				t.Error("a script was retried")
			}
			set("true")
			cronRun(t, tab, shell)
			state()
			if f := s.Failures()[0]; f.State != FailureResolved || f.By != ByRun {
				t.Errorf("%+v", f)
			}
			// Without the directory the command runs all the same.
			set("echo still; exit 4")
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			if out, code := cronRun(t, tab, shell); code != 4 || !strings.Contains(out, "still") {
				t.Errorf("without the directory: %d %q", code, out)
			}
		})
	}
}

func TestCronLinesLearnToReport(t *testing.T) {
	tab := fakeCrontab(t, "")
	dir := t.TempDir()
	job := func(id, cmd string) *Job {
		return &Job{ID: id, Schedule: "CRON_TZ=America/Los_Angeles 30 3 * * *", Type: JobTypeSystem, Command: cmd, Enabled: true}
	}
	plain, err := CrontabLine(job("a", "/opt/acme/copy"), CrontabMarker)
	if err != nil {
		t.Fatal(err)
	}
	hand := "0 1 * * * nice /opt/acme/b " + CrontabMarker + " CONDUIT-JOB-ID:b"
	other := "5 5 * * * /opt/acme/mine"
	if err := os.WriteFile(tab, []byte(strings.Join([]string{other, plain, hand}, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	jobs := `[{"id":"a","schedule":"CRON_TZ=America/Los_Angeles 30 3 * * *","type":"system","command":"/opt/acme/copy","enabled":true},
		{"id":"b","schedule":"0 1 * * *","type":"system","command":"/opt/acme/b","enabled":true}]`
	if err := os.WriteFile(filepath.Join(dir, "cron_jobs.json"), []byte(jobs), 0o600); err != nil {
		t.Fatal(err)
	}
	start := func(runs string) *Scheduler {
		s := New(dir, nil, WithFailures(filepath.Join(dir, "f.json")), WithRunReports(runs))
		if err := s.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Stop)
		return s
	}
	lines := func() []string {
		raw, _ := os.ReadFile(tab)
		return strings.Split(strings.TrimSpace(string(raw)), "\n")
	}
	s := start(filepath.Join(dir, "runs"))
	got := lines()
	if len(got) != 3 || got[0] != other || got[2] != hand || !strings.Contains(got[1], filepath.Join(dir, "runs")) || !s.Reports("a") || s.Reports("b") {
		t.Fatalf("%q", got)
	}
	if i, k := strings.Index(got[1], "exit 0"), strings.Index(got[1], "_c="); i < 0 || k < i {
		t.Error("a run the zone guard turns away would report")
	}
	s.Stop()
	start(filepath.Join(dir, "moved"))
	if again := lines(); strings.Count(again[1], "_c='") != 1 || !strings.Contains(again[1], filepath.Join(dir, "moved")) {
		t.Errorf("after the directory moved: %q", again[1])
	}
}

func TestMissedCronScript(t *testing.T) {
	fakeCrontab(t, "")
	s, _ := failScheduler(t, nil, WithRunReports(t.TempDir()))
	if err := s.AddJob(&Job{ID: "m", Name: "M", Schedule: "0 * * * *", Type: JobTypeSystem, Command: "x", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s.collectRuns(now)
	if len(s.Failures()) != 0 {
		t.Fatal("missed before it was due")
	}
	later := now.Add(63 * time.Minute)
	s.collectRuns(later)
	fs := s.Failures()
	if len(fs) != 1 || fs[0].Cause != CauseMissed || fs[0].Count != 1 {
		t.Fatalf("%+v", fs)
	}
	s.collectRuns(later.Add(10 * time.Second))
	if fs = s.Failures(); fs[0].Count != 1 {
		t.Error("one miss is counted twice")
	}
	// One that has started is not missed, however long it takes.
	start := filepath.Join(s.runDir, fmt.Sprintf("%s.%d.99", runKey("m"), later.Add(60*time.Minute).Unix()))
	if err := os.WriteFile(start, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s.collectRuns(later.Add(61 * time.Minute))
	if fs = s.Failures(); fs[0].Count != 1 {
		t.Error("a running script counts as missed")
	}
}

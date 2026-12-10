package housekeeping

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func newRunner(t *testing.T, tasks ...Task) (*Runner, *memHistory, *memLease, *clock) {
	t.Helper()
	reg := NewRegistry()
	for _, task := range tasks {
		if err := reg.Register(task); err != nil {
			t.Fatal(err)
		}
	}
	h, l := &memHistory{}, &memLease{}
	c := &clock{t: time.Date(2026, 3, 1, 3, 0, 0, 0, time.UTC)}
	return &Runner{Registry: reg, History: h, Lease: l, Holder: "test:1", Now: c.Now}, h, l, c
}

func TestRunner_DueTasksRecordedAndNotRepeated(t *testing.T) {
	a, b := newTestTask("a_task", 24*time.Hour), newTestTask("b_task", time.Hour)
	r, h, l, c := newRunner(t, a, b)
	ctx := context.Background()

	rep, err := r.Run(ctx, Request{Trigger: TriggerScheduler})
	if err != nil || len(rep.Runs) != 2 || rep.Failed() != 0 {
		t.Fatalf("first run: %+v, %v", rep, err)
	}
	if got := h.all(); len(got) != 2 || got[0].Task != "a_task" || got[0].Trigger != TriggerScheduler || got[0].Holder != "test:1" {
		t.Fatalf("history = %+v", got)
	}
	if l.released != 1 {
		t.Fatalf("lease not released: %d", l.released)
	}

	c.Add(2 * time.Hour)
	rep, err = r.Run(ctx, Request{Trigger: TriggerScheduler})
	if err != nil || len(rep.Runs) != 1 || rep.Runs[0].Run.Task != "b_task" {
		t.Fatalf("second run: %+v, %v", rep, err)
	}
	if strings.Join(rep.NotDue, ",") != "a_task" {
		t.Fatalf("not due = %v", rep.NotDue)
	}
	if a.count() != 1 || b.count() != 2 {
		t.Fatalf("runs a=%d b=%d", a.count(), b.count())
	}
}

func TestRunner_LegacyOnlyWhenAsked(t *testing.T) {
	leg := newTestTask("session_cleanup", 0)
	leg.spec.Legacy, leg.spec.Destructive = true, true
	r, _, _, _ := newRunner(t, leg, newTestTask("a_task", time.Hour))
	rep, err := r.Run(context.Background(), Request{Trigger: TriggerScheduler})
	if err != nil || len(rep.Runs) != 1 || leg.count() != 0 {
		t.Fatalf("scheduler ran the legacy task: %+v, %v", rep, err)
	}
	if _, err := r.Run(context.Background(), Request{Trigger: TriggerCLI, IncludeLegacy: true}); err != nil || leg.count() != 1 {
		t.Fatalf("CLI did not run the legacy task: %v", err)
	}
}

func TestRunner_LeaseHeldByOther(t *testing.T) {
	a := newTestTask("a_task", time.Hour)
	r, h, l, c := newRunner(t, a)
	_ = l.Acquire(context.Background(), "cli:host:99", c.Now(), LeaseTTL)
	_, err := r.Run(context.Background(), Request{Trigger: TriggerScheduler})
	var held *LeaseHeldError
	if !errors.As(err, &held) || held.Info.Holder != "cli:host:99" || !errors.Is(err, ErrLeaseHeld) {
		t.Fatalf("err = %v", err)
	}
	if a.count() != 0 || len(h.all()) != 0 {
		t.Fatal("ran without the lease")
	}
	// An expired lease is free.
	c.Add(LeaseTTL + time.Second)
	if _, err := r.Run(context.Background(), Request{Trigger: TriggerScheduler}); err != nil || a.count() != 1 {
		t.Fatalf("expired lease not taken: %v", err)
	}
}

func TestRunner_SingleFlight(t *testing.T) {
	a := newTestTask("a_task", time.Hour)
	a.block = make(chan struct{})
	r, _, _, _ := newRunner(t, a)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = r.Run(context.Background(), Request{Trigger: TriggerScheduler})
	}()
	for a.count() == 0 {
		time.Sleep(time.Millisecond)
	}
	if _, err := r.Run(context.Background(), Request{Trigger: TriggerCLI, Tasks: []string{"a_task"}}); !errors.Is(err, ErrBusy) {
		t.Fatalf("second run: %v", err)
	}
	close(a.block)
	wg.Wait()
}

func TestRunner_GateStopsAndResumes(t *testing.T) {
	a, b := newTestTask("a_task", time.Hour), newTestTask("b_task", time.Hour)
	r, _, _, _ := newRunner(t, a, b)
	calls := 0
	gate := func(time.Time) string {
		calls++
		if calls == 2 {
			return "turns processing"
		}
		return ""
	}
	rep, err := r.Run(context.Background(), Request{Trigger: TriggerScheduler, Gate: gate})
	if err != nil || rep.Stopped != "turns processing" || len(rep.Runs) != 1 || b.count() != 0 {
		t.Fatalf("gate: %+v, %v", rep, err)
	}
	// Next tick: only the task that did not run is due.
	rep, err = r.Run(context.Background(), Request{Trigger: TriggerScheduler})
	if err != nil || len(rep.Runs) != 1 || rep.Runs[0].Run.Task != "b_task" {
		t.Fatalf("resume: %+v, %v", rep, err)
	}
}

func TestRunner_FailureTimeoutAndPanic(t *testing.T) {
	fail := newTestTask("fail_task", time.Hour)
	fail.fn = func(context.Context) Result { return Result{OK: false, Err: errors.New("disk on fire")} }
	slow := newTestTask("slow_task", time.Hour)
	slow.fn = func(ctx context.Context) Result {
		<-ctx.Done()
		return Result{OK: false, Summary: "interrupted"}
	}
	boom := newTestTask("boom_task", time.Hour)
	boom.fn = func(context.Context) Result { panic("kaboom") }
	after := newTestTask("after_task", time.Hour)
	r, h, _, c := newRunner(t, fail, slow, boom, after)
	r.TaskTimeout = 20 * time.Millisecond

	rep, err := r.Run(context.Background(), Request{Trigger: TriggerCLI})
	if err != nil || len(rep.Runs) != 4 || rep.Failed() != 3 {
		t.Fatalf("run: %+v, %v", rep, err)
	}
	byTask := map[string]Run{}
	for _, run := range h.all() {
		byTask[run.Task] = run
	}
	if byTask["fail_task"].Summary != "disk on fire" || byTask["fail_task"].Outcome != OutcomeFailed {
		t.Errorf("fail_task: %+v", byTask["fail_task"])
	}
	if !strings.HasPrefix(byTask["slow_task"].Summary, "timeout after") {
		t.Errorf("slow_task: %+v", byTask["slow_task"])
	}
	if !strings.Contains(byTask["boom_task"].Summary, "panic: kaboom") {
		t.Errorf("boom_task: %+v", byTask["boom_task"])
	}
	if byTask["after_task"].Outcome != OutcomeOK {
		t.Errorf("a failure stopped later tasks: %+v", byTask["after_task"])
	}
	// Failed tasks back off: not due 10 minutes later, due after an hour.
	c.Add(10 * time.Minute)
	rep, _ = r.Run(context.Background(), Request{Trigger: TriggerCLI})
	if len(rep.Runs) != 0 {
		t.Fatalf("failed tasks retried before the backoff: %+v", rep.Runs)
	}
	c.Add(time.Hour)
	rep, _ = r.Run(context.Background(), Request{Trigger: TriggerCLI})
	if len(rep.Runs) != 4 {
		t.Fatalf("after backoff: %d runs", len(rep.Runs))
	}
}

func TestRunner_DryRunRecordsNothingAndTakesNoLease(t *testing.T) {
	a := newTestTask("a_task", time.Hour)
	r, h, l, c := newRunner(t, a)
	_ = l.Acquire(context.Background(), "someone-else", c.Now(), LeaseTTL)
	rep, err := r.Run(context.Background(), Request{Trigger: TriggerCLI, DryRun: true})
	if err != nil || len(rep.Runs) != 1 || !rep.Runs[0].Run.DryRun || !a.dry[0] {
		t.Fatalf("dry run: %+v, %v", rep, err)
	}
	if len(h.all()) != 0 {
		t.Fatal("dry run recorded history")
	}
}

func TestRunner_NamedTasksForcedAndUnknownRefused(t *testing.T) {
	a := newTestTask("a_task", time.Hour)
	a.spec.Policy = PolicyOff
	r, _, _, _ := newRunner(t, a)
	if _, err := r.Run(context.Background(), Request{Trigger: TriggerCLI, Tasks: []string{"nope"}}); err == nil || !strings.Contains(err.Error(), "unknown task") {
		t.Fatalf("unknown: %v", err)
	}
	rep, err := r.Run(context.Background(), Request{Trigger: TriggerCLI})
	if err != nil || len(rep.Runs) != 0 {
		t.Fatalf("off task ran as due: %+v", rep)
	}
	if _, err := r.Run(context.Background(), Request{Trigger: TriggerCLI, Tasks: []string{"a_task"}}); err != nil || a.count() != 1 {
		t.Fatalf("named off task not run: %v", err)
	}
}

func TestRunner_ReportPolicyForcesDryRunForDestructive(t *testing.T) {
	d := newTestTask("d_task", time.Hour)
	d.spec.Destructive, d.spec.Policy = true, PolicyReport
	r, h, _, _ := newRunner(t, d)
	if _, err := r.Run(context.Background(), Request{Trigger: TriggerCLI, Tasks: []string{"d_task"}}); err != nil {
		t.Fatal(err)
	}
	if !d.dry[0] {
		t.Fatal("report-policy destructive task ran for real")
	}
	if runs := h.all(); len(runs) != 1 || !runs[0].DryRun {
		t.Fatalf("history = %+v", runs)
	}
}

// blockingTask returns a task that waits for its context to end (or for
// d, when d > 0) and reports whether its context was cancelled.
func blockingTask(name string, d time.Duration) *testTask {
	t := newTestTask(name, time.Hour)
	t.fn = func(ctx context.Context) Result {
		if d > 0 {
			select {
			case <-ctx.Done():
				return Result{OK: false, Summary: "interrupted"}
			case <-time.After(d):
				return Result{OK: true, Summary: "finished"}
			}
		}
		<-ctx.Done()
		return Result{OK: false, Summary: "interrupted"}
	}
	return t
}

// H2: a lease held by another holder (or expired) stops the run at once.
func TestRunner_LeaseLostStopsRun(t *testing.T) {
	a, b := blockingTask("a_task", 0), newTestTask("b_task", time.Hour)
	r, h, l, _ := newRunner(t, a, b)
	r.Now = nil // real time: the renewal loop runs on timers
	r.leaseTTL, r.renewEvery = time.Second, 10*time.Millisecond
	l.renewErr = fmt.Errorf("renew: %w (lost by test:1)", ErrLeaseHeld)
	rep, err := r.Run(context.Background(), Request{Trigger: TriggerScheduler})
	if err != nil || rep.Stopped != "lease lost" || len(rep.Runs) != 1 || b.count() != 0 {
		t.Fatalf("lease lost: %+v, %v", rep, err)
	}
	if strings.Join(rep.NotRun, ",") != "b_task" {
		t.Fatalf("not run = %v", rep.NotRun)
	}
	if runs := h.all(); len(runs) != 1 || runs[0].Outcome != OutcomeFailed {
		t.Fatalf("history = %+v", runs)
	}
}

// H2: transient renewal errors (busy, locked, timeouts) are retried and do
// not stop the run when a later renewal succeeds.
func TestRunner_TransientRenewalErrorsRetried(t *testing.T) {
	// The task outlives several renewals by a wide margin, and the lease's
	// expiry (10 s) is far from anything the retries could reach.
	a := blockingTask("a_task", 1500*time.Millisecond)
	r, _, l, _ := newRunner(t, a)
	r.Now = nil
	r.leaseTTL, r.renewEvery = 10*time.Second, 20*time.Millisecond
	busy := errors.New("database is locked (5) (SQLITE_BUSY)")
	l.renewErrs = []error{busy, busy, context.DeadlineExceeded, busy}
	var logs []string
	var mu sync.Mutex
	r.Logf = func(f string, args ...any) { mu.Lock(); logs = append(logs, fmt.Sprintf(f, args...)); mu.Unlock() }
	rep, err := r.Run(context.Background(), Request{Trigger: TriggerScheduler})
	if err != nil || rep.Stopped != "" || rep.Failed() != 0 {
		t.Fatalf("transient errors stopped the run: %+v, %v", rep, err)
	}
	mu.Lock()
	defer mu.Unlock()
	retries := 0
	for _, line := range logs {
		if strings.Contains(line, "lease renewal failed, retrying") {
			retries++
		}
	}
	if retries != 4 {
		t.Fatalf("each failure must be logged: %d retry lines in %v", retries, logs)
	}
}

// H2: renewal that keeps failing gives up shortly before the lease expires.
func TestRunner_RenewalFailingUntilExpiryStops(t *testing.T) {
	a := blockingTask("a_task", 0)
	r, _, l, _ := newRunner(t, a)
	r.Now = nil
	// TTL 2 s, margin TTL/10 = 200 ms: renewal must give up between about
	// 1.8 s and the expiry at 2 s; the bounds below leave 5x slack around
	// that window on the early side and stop at the expiry itself.
	r.leaseTTL, r.renewEvery = 2*time.Second, 20*time.Millisecond
	l.renewErr = errors.New("database is locked")
	start := time.Now()
	rep, err := r.Run(context.Background(), Request{Trigger: TriggerScheduler})
	if err != nil || len(rep.Runs) != 1 || rep.Runs[0].Run.Outcome != OutcomeFailed {
		t.Fatalf("run = %+v, %v", rep, err)
	}
	took := time.Since(start)
	if took < time.Second {
		t.Fatalf("renewal gave up after %v, long before the margin", took)
	}
	if took >= 2*time.Second+500*time.Millisecond {
		t.Fatalf("renewal gave up after %v, past the lease's expiry", took)
	}
}

// H2: losing the lease never interrupts a legacy task (session cleanup,
// VACUUM) mid-way: it finishes, and the run stops before the next task.
func TestRunner_LeaseLostDoesNotInterruptLegacyTask(t *testing.T) {
	leg := blockingTask("database_maintenance", 150*time.Millisecond)
	leg.spec.Legacy = true
	b := newTestTask("b_task", time.Hour)
	r, _, l, _ := newRunner(t, leg, b)
	r.Now = nil
	r.leaseTTL, r.renewEvery = time.Second, 10*time.Millisecond
	l.renewErr = ErrLeaseHeld
	rep, err := r.Run(context.Background(), Request{Trigger: TriggerCLI, IncludeLegacy: true})
	if err != nil || len(rep.Runs) != 1 || rep.Runs[0].Run.Outcome != OutcomeOK || rep.Runs[0].Run.Summary != "finished" {
		t.Fatalf("legacy task interrupted: %+v, %v", rep, err)
	}
	if rep.Stopped != "lease lost" || b.count() != 0 {
		t.Fatalf("run went on after losing the lease: %+v", rep)
	}
}

// M6: destructive tasks run by name never delete without --apply, never
// with a policy that is not on, and never from the agent's tool shell.
func TestRunner_DestructiveByNameRules(t *testing.T) {
	d := newTestTask("purge_task", time.Hour)
	d.spec.Destructive, d.spec.Policy = true, PolicyReport
	r, h, _, _ := newRunner(t, d)
	ctx := context.Background()

	if _, err := r.Run(ctx, Request{Trigger: TriggerCLI, Tasks: []string{"purge_task"}}); err != nil || !d.dry[0] {
		t.Fatalf("named without --apply: dry=%v, %v", d.dry, err)
	}
	_, err := r.Run(ctx, Request{Trigger: TriggerCLI, Tasks: []string{"purge_task"}, Apply: true})
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "maintenance.scheduler.tasks.purge_task.policy") {
		t.Fatalf("--apply with policy report: %v", err)
	}
	r.Overrides = map[string]Override{"purge_task": {Policy: PolicyOn}}
	_, err = r.Run(ctx, Request{Trigger: TriggerCLI, Tasks: []string{"purge_task"}, Apply: true, ToolShell: true})
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "CONDUIT_TOOL_SHELL") {
		t.Fatalf("--apply from the tool shell: %v", err)
	}
	if _, err := r.Run(ctx, Request{Trigger: TriggerCLI, Tasks: []string{"purge_task"}, Apply: true}); err != nil || d.dry[len(d.dry)-1] {
		t.Fatalf("--apply with policy on: dry=%v, %v", d.dry, err)
	}
	if _, err := r.Run(ctx, Request{Trigger: TriggerCLI, Apply: true}); !errors.Is(err, ErrRefused) {
		t.Fatalf("--apply without a task name: %v", err)
	}
	// Due run from the tool shell: dry even with policy on.
	h.runs = nil
	if _, err := r.Run(ctx, Request{Trigger: TriggerCLI, ToolShell: true}); err != nil || !d.dry[len(d.dry)-1] {
		t.Fatalf("due run from the tool shell deleted: dry=%v, %v", d.dry, err)
	}
	// An off policy is never applied either.
	r.Overrides = map[string]Override{"purge_task": {Policy: PolicyOff}}
	if _, err := r.Run(ctx, Request{Trigger: TriggerCLI, Tasks: []string{"purge_task"}, Apply: true}); !errors.Is(err, ErrRefused) {
		t.Fatalf("--apply with policy off: %v", err)
	}
	// Legacy tasks are unchanged: named, they run for real without --apply.
	leg := newTestTask("session_cleanup", 0)
	leg.spec.Legacy, leg.spec.Destructive = true, true
	r2, _, _, _ := newRunner(t, leg)
	if _, err := r2.Run(ctx, Request{Trigger: TriggerCLI, Tasks: []string{"session_cleanup"}}); err != nil || leg.dry[0] {
		t.Fatalf("legacy named: dry=%v, %v", leg.dry, err)
	}
}

// M2: a CLI run waiting for the lease makes the scheduler stop between
// tasks; the waiter row is cleared once the CLI has the lease.
func TestScheduler_YieldsToWaitingCLI(t *testing.T) {
	a, b := newTestTask("a_task", time.Hour), newTestTask("b_task", time.Hour)
	r, _, l, c := newRunner(t, a, b)
	s := &Scheduler{Runner: r, Window: Window{Inside: func(time.Time) bool { return true }}}
	a.fn = func(context.Context) Result {
		_ = l.MarkWaiting(context.Background(), "cli:x:1:ab", c.Now(), c.Now().Add(time.Minute))
		return Result{OK: true}
	}
	rep, err := s.RunOnce(context.Background())
	if err != nil || rep == nil || len(rep.Runs) != 1 || !strings.Contains(rep.Stopped, "yielding to cli:x:1:ab") || b.count() != 0 {
		t.Fatalf("scheduler did not yield: %+v, %v", rep, err)
	}
	if strings.Join(rep.NotRun, ",") != "b_task" {
		t.Fatalf("not run = %v", rep.NotRun)
	}
	// While the waiter is there no new scheduled run starts either.
	if rep, _ := s.RunOnce(context.Background()); rep != nil {
		t.Fatalf("scheduler started a run with a waiter: %+v", rep)
	}
}

func TestAcquireWait_MarksAndClearsWaiter(t *testing.T) {
	l := &memLease{}
	c := &clock{t: time.Unix(0, 0)}
	_ = l.Acquire(context.Background(), "gateway:h:1:aa", c.Now(), time.Minute)
	seen := make(chan *LeaseInfo, 1)
	go func() {
		for {
			if w, _ := l.Waiting(context.Background(), c.Now()); w != nil {
				seen <- w
				_ = l.Release(context.Background(), "gateway:h:1:aa")
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	if err := AcquireWait(context.Background(), l, "cli:h:2:bb", time.Minute, time.Hour, time.Millisecond, c.Now); err != nil {
		t.Fatal(err)
	}
	if w := <-seen; w.Holder != "cli:h:2:bb" {
		t.Fatalf("waiter = %+v", w)
	}
	if w, _ := l.Waiting(context.Background(), c.Now()); w != nil {
		t.Fatalf("waiter not cleared: %+v", w)
	}
}

func TestScheduler_WindowAndBusy(t *testing.T) {
	a := newTestTask("a_task", time.Hour)
	leg := newTestTask("session_cleanup", 0)
	leg.spec.Legacy, leg.spec.Destructive = true, true
	r, _, _, c := newRunner(t, a, leg)
	w, _ := ParseWindow("02:00-05:00", time.UTC)
	busy := ""
	s := &Scheduler{Runner: r, Window: w, Busy: func() string { return busy }}
	var after int
	s.After = func(*RunReport, error) { after++ }

	c.t = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	if rep, err := s.RunOnce(context.Background()); rep != nil || err != nil || a.count() != 0 {
		t.Fatalf("ran outside the window: %v %v", rep, err)
	}
	c.t = time.Date(2026, 3, 1, 3, 0, 0, 0, time.UTC)
	busy = "2 turn(s) processing"
	if rep, _ := s.RunOnce(context.Background()); rep != nil || a.count() != 0 {
		t.Fatal("ran while busy")
	}
	busy = ""
	rep, err := s.RunOnce(context.Background())
	if err != nil || rep == nil || len(rep.Runs) != 1 || a.count() != 1 || leg.count() != 0 || after != 1 {
		t.Fatalf("in window: %+v %v (legacy runs %d)", rep, err, leg.count())
	}
	if last := s.LastRun(); last.Report != rep || last.At.IsZero() {
		t.Fatalf("LastRun = %+v", last)
	}
	// Nothing due: no report, After not called.
	if rep, _ := s.RunOnce(context.Background()); rep != nil || after != 1 {
		t.Fatalf("nothing due produced a report: %+v", rep)
	}
}

func TestScheduler_LeaseHeldIsQuiet(t *testing.T) {
	a := newTestTask("a_task", time.Hour)
	r, _, l, c := newRunner(t, a)
	_ = l.Acquire(context.Background(), "cli:x:1", c.Now(), LeaseTTL)
	s := &Scheduler{Runner: r, Window: Window{Inside: func(time.Time) bool { return true }}}
	if rep, err := s.RunOnce(context.Background()); rep != nil || err != nil {
		t.Fatalf("held lease: %v %v", rep, err)
	}
}

func TestScheduler_StartStops(t *testing.T) {
	a := newTestTask("a_task", time.Hour)
	r, _, _, _ := newRunner(t, a)
	s := &Scheduler{Runner: r, Window: Window{Inside: func(time.Time) bool { return true }}, Tick: time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	wait := s.Start(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for a.count() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	wait()
	if a.count() != 1 {
		t.Fatalf("runs = %d (due once an hour)", a.count())
	}
}

func TestAcquireWait(t *testing.T) {
	l := &memLease{}
	c := &clock{t: time.Unix(0, 0)}
	_ = l.Acquire(context.Background(), "other", c.Now(), time.Minute)
	err := AcquireWait(context.Background(), l, "me", time.Minute, 0, time.Millisecond, c.Now)
	if !errors.Is(err, ErrLeaseHeld) {
		t.Fatalf("no wait: %v", err)
	}
	// The holder releases while we wait.
	go func() {
		time.Sleep(5 * time.Millisecond)
		_ = l.Release(context.Background(), "other")
	}()
	if err := AcquireWait(context.Background(), l, "me", time.Minute, time.Hour, time.Millisecond, c.Now); err != nil {
		t.Fatalf("wait: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = l.Acquire(context.Background(), "me", c.Now(), time.Minute)
	if err := AcquireWait(ctx, l, "third", time.Minute, time.Hour, time.Millisecond, c.Now); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled wait: %v", err)
	}
}

func TestRunner_SpecTimeoutWinsOverRunnerDefault(t *testing.T) {
	slow := newTestTask("slow_task", time.Hour)
	slow.spec.Timeout = 5 * time.Millisecond
	slow.fn = func(ctx context.Context) Result {
		<-ctx.Done()
		return Result{OK: false, Summary: "interrupted"}
	}
	r, h, _, _ := newRunner(t, slow)
	r.TaskTimeout = time.Hour
	if _, err := r.Run(context.Background(), Request{Trigger: TriggerCLI}); err != nil {
		t.Fatal(err)
	}
	if runs := h.all(); len(runs) != 1 || !strings.HasPrefix(runs[0].Summary, "timeout after 5ms") {
		t.Fatalf("history = %+v", runs)
	}
}

// M6/item 4: policy "report" makes every task a dry run, destructive or
// not, whether due (scheduler) or named (CLI); "off" is never due.
func TestRunner_ReportPolicyDryRunsEveryTask(t *testing.T) {
	a := newTestTask("a_task", time.Hour)
	r, h, _, _ := newRunner(t, a)
	r.Overrides = map[string]Override{"a_task": {Policy: PolicyReport}}
	s := &Scheduler{Runner: r, Window: Window{Inside: func(time.Time) bool { return true }}}
	if rep, err := s.RunOnce(context.Background()); err != nil || rep == nil || !a.dry[0] {
		t.Fatalf("scheduled report task: dry=%v, %+v, %v", a.dry, rep, err)
	}
	// Recorded as a dry run, and that counts: not due again at once.
	if runs := h.all(); len(runs) != 1 || !runs[0].DryRun {
		t.Fatalf("history = %+v", runs)
	}
	if rep, _ := s.RunOnce(context.Background()); rep != nil {
		t.Fatalf("report task re-ran at once: %+v", rep)
	}
	if _, err := r.Run(context.Background(), Request{Trigger: TriggerCLI, Tasks: []string{"a_task"}}); err != nil || !a.dry[1] {
		t.Fatalf("named report task: dry=%v, %v", a.dry, err)
	}
	r.Overrides = map[string]Override{"a_task": {Policy: PolicyOff}}
	rep, err := r.Run(context.Background(), Request{Trigger: TriggerCLI})
	if err != nil || len(rep.Runs) != 0 || a.count() != 2 {
		t.Fatalf("off task ran as due: %+v, %v", rep, err)
	}
	r.Overrides = map[string]Override{"a_task": {Policy: PolicyOn}}
	if _, err := r.Run(context.Background(), Request{Trigger: TriggerCLI, Tasks: []string{"a_task"}}); err != nil || a.dry[2] {
		t.Fatalf("named on task: dry=%v, %v", a.dry, err)
	}
}

// Item 6: the waiter row reaches at most TTL + 5 min ahead and is
// refreshed while the CLI polls.
func TestAcquireWait_WaiterCappedAndRefreshed(t *testing.T) {
	l := &memLease{}
	c := &clock{t: time.Unix(1000, 0)}
	t0 := c.Now()
	_ = l.Acquire(context.Background(), "gateway:h:1:aa", t0, 10*time.Hour)
	done := make(chan error, 1)
	go func() {
		done <- AcquireWait(context.Background(), l, "cli:h:2:bb", time.Minute, 10*time.Hour, time.Millisecond, c.Now)
	}()
	waitFor := func(want time.Time) {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			l.mu.Lock()
			w := l.waiter
			l.mu.Unlock()
			if w != nil && w.Expires.Equal(want) {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("waiter never reached %v", want)
	}
	waitFor(t0.Add(time.Minute + 5*time.Minute)) // capped, not t0+10h
	c.Add(2 * time.Minute)
	waitFor(t0.Add(2*time.Minute + 6*time.Minute)) // refreshed
	_ = l.Release(context.Background(), "gateway:h:1:aa")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

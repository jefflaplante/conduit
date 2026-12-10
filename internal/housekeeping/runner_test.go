package housekeeping

import (
	"context"
	"errors"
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

func TestRunner_LeaseLostStopsRun(t *testing.T) {
	a := newTestTask("a_task", time.Hour)
	a.fn = func(ctx context.Context) Result {
		<-ctx.Done() // a long task, interrupted when the lease is lost
		return Result{OK: false, Summary: "interrupted"}
	}
	b := newTestTask("b_task", time.Hour)
	r, h, l, _ := newRunner(t, a, b)
	r.renewEvery = time.Millisecond
	l.renewErr = errors.New("lease row gone")
	rep, err := r.Run(context.Background(), Request{Trigger: TriggerScheduler})
	if err != nil || rep.Stopped != "lease lost" || len(rep.Runs) != 1 || b.count() != 0 {
		t.Fatalf("lease lost: %+v, %v", rep, err)
	}
	if runs := h.all(); len(runs) != 1 || runs[0].Outcome != OutcomeFailed {
		t.Fatalf("history = %+v", runs)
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

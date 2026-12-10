package housekeeping

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"time"
)

// Defaults for one run.
const (
	DefaultTaskTimeout = 10 * time.Minute
	DefaultRunBudget   = 30 * time.Minute
)

// Gate is asked before every task of a scheduled run. It returns "" to go
// on, or why the run must stop now (draining, turns processing, outside the
// window). The remaining tasks stay due and run at the next tick.
type Gate func(now time.Time) (stop string)

// ErrBusy is returned when a run is already in progress in this process.
var ErrBusy = errors.New("housekeeping: a run is already in progress")

// Runner runs tasks from a registry under the lease and records each run.
// One Runner serves one process; Run is single-flight.
type Runner struct {
	Registry *Registry
	History  History // nil: nothing is recorded and every task is due
	Lease    Lease   // nil: no cross-process lock (tests, read-only uses)
	Holder   string
	// Overrides are the owner's per-task settings.
	Overrides   map[string]Override
	TaskTimeout time.Duration // 0 = DefaultTaskTimeout
	Budget      time.Duration // 0 = DefaultRunBudget
	Now         func() time.Time
	// Logf, when set, gets one line per task.
	Logf func(format string, args ...any)

	// renewEvery overrides LeaseTTL/3 (tests).
	renewEvery time.Duration

	mu sync.Mutex
}

// Request says what to run.
type Request struct {
	Trigger Trigger
	// Tasks names tasks to run now whatever their schedule or policy (in
	// this order). Empty means every due task in registry order.
	Tasks []string
	// IncludeLegacy lets a due-task run include Legacy tasks (the CLI);
	// the in-process scheduler leaves it false.
	IncludeLegacy bool
	// DryRun asks every task for a plan only. Dry runs take no lease and
	// record nothing: they change nothing, gateway.db included.
	DryRun bool
	Gate   Gate
	// LeaseWait is how long to wait for a held lease (0 = fail at once).
	LeaseWait time.Duration
}

// TaskRun is one task's run in a RunReport.
type TaskRun struct {
	Spec   Spec   `json:"spec"`
	Run    Run    `json:"run"`
	Result Result `json:"result"`
}

// RunReport is what Run did.
type RunReport struct {
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished"`
	Holder   string    `json:"holder"`
	DryRun   bool      `json:"dry_run,omitempty"`
	Runs     []TaskRun `json:"runs"`
	// NotDue lists due-run candidates that were not due yet.
	NotDue []string `json:"not_due,omitempty"`
	// Stopped says why the run ended before its last task ("" = it did not).
	Stopped string `json:"stopped,omitempty"`
}

// Failed counts the failed task runs.
func (r *RunReport) Failed() int {
	n := 0
	for _, tr := range r.Runs {
		if tr.Run.Outcome == OutcomeFailed {
			n++
		}
	}
	return n
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Runner) logf(format string, args ...any) {
	if r.Logf != nil {
		r.Logf(format, args...)
	}
}

// Spec returns t's spec with the owner's override applied.
func (r *Runner) Spec(t Task) Spec {
	s := t.Spec()
	return Effective(s, r.Overrides[s.Name])
}

// States returns the due-ness state per task ({} without a history).
func (r *Runner) States(ctx context.Context) (map[string]TaskState, error) {
	if r.History == nil {
		return map[string]TaskState{}, nil
	}
	return r.History.States(ctx)
}

// plan resolves the tasks a request runs.
func (r *Runner) plan(ctx context.Context, req Request) (tasks []Task, notDue []string, err error) {
	if len(req.Tasks) > 0 {
		for _, name := range req.Tasks {
			t, ok := r.Registry.Get(name)
			if !ok {
				return nil, nil, fmt.Errorf("housekeeping: unknown task %q (tasks: %v)", name, r.Registry.Names())
			}
			tasks = append(tasks, t)
		}
		return tasks, nil, nil
	}
	states, err := r.States(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("housekeeping: read run history: %w", err)
	}
	now := r.now()
	for _, t := range r.Registry.Tasks() {
		s := r.Spec(t)
		if s.Legacy && !req.IncludeLegacy {
			continue
		}
		if !Due(s, states[s.Name], now) {
			if s.Policy != PolicyOff {
				notDue = append(notDue, s.Name)
			}
			continue
		}
		tasks = append(tasks, t)
	}
	return tasks, notDue, nil
}

// Run runs the request's tasks under the lease. It returns ErrBusy when
// this process already runs, a *LeaseHeldError when another holds the
// lease, and otherwise a RunReport (task failures are in the report, not the
// error).
func (r *Runner) Run(ctx context.Context, req Request) (*RunReport, error) {
	if !r.mu.TryLock() {
		return nil, ErrBusy
	}
	defer r.mu.Unlock()

	tasks, notDue, err := r.plan(ctx, req)
	if err != nil {
		return nil, err
	}
	rep := &RunReport{Started: r.now(), Holder: r.Holder, DryRun: req.DryRun, NotDue: notDue}
	if len(tasks) == 0 {
		rep.Finished = r.now()
		return rep, nil
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if r.Lease != nil && !req.DryRun {
		if err := AcquireWait(ctx, r.Lease, r.Holder, LeaseTTL, req.LeaseWait, 5*time.Second, r.now); err != nil {
			return nil, err
		}
		stopRenew := r.renew(runCtx, cancel)
		defer func() {
			stopRenew()
			// Released with a fresh context: the run's may be cancelled.
			relCtx, relCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer relCancel()
			if err := r.Lease.Release(relCtx, r.Holder); err != nil {
				r.logf("housekeeping: release lease: %v", err)
			}
		}()
	}

	budget := r.Budget
	if budget <= 0 {
		budget = DefaultRunBudget
	}
	budgetCtx, budgetCancel := context.WithTimeout(runCtx, budget)
	defer budgetCancel()

	for _, t := range tasks {
		if req.Gate != nil {
			if stop := req.Gate(r.now()); stop != "" {
				rep.Stopped = stop
				break
			}
		}
		if err := budgetCtx.Err(); err != nil {
			rep.Stopped = stopReason(ctx, runCtx, err)
			break
		}
		tr := r.runOne(budgetCtx, t, req)
		rep.Runs = append(rep.Runs, tr)
		if !req.DryRun && r.History != nil {
			// Recorded with a fresh context so a cancelled run still
			// leaves its last row.
			recCtx, recCancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := r.History.Record(recCtx, tr.Run); err != nil {
				r.logf("housekeeping: record %s: %v", tr.Run.Task, err)
			}
			recCancel()
		}
	}
	rep.Finished = r.now()
	return rep, nil
}

func stopReason(parent, run context.Context, err error) string {
	switch {
	case parent.Err() != nil:
		return "cancelled"
	case run.Err() != nil:
		return "lease lost"
	case errors.Is(err, context.DeadlineExceeded):
		return "run budget exhausted"
	}
	return err.Error()
}

// renew keeps the lease alive every LeaseTTL/3 until stopped; losing it
// cancels the run.
func (r *Runner) renew(ctx context.Context, cancel context.CancelFunc) (stop func()) {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		every := r.renewEvery
		if every <= 0 {
			every = LeaseTTL / 3
		}
		tick := time.NewTicker(every)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-tick.C:
				if err := r.Lease.Renew(ctx, r.Holder, r.now(), LeaseTTL); err != nil {
					r.logf("housekeeping: %v; stopping the run", err)
					cancel()
					return
				}
			}
		}
	}()
	return func() { close(done); wg.Wait() }
}

// runOne runs t with its timeout and turns the result into a Run.
func (r *Runner) runOne(ctx context.Context, t Task, req Request) TaskRun {
	s := r.Spec(t)
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = r.TaskTimeout
	}
	if timeout <= 0 {
		timeout = DefaultTaskTimeout
	}
	// A destructive task whose policy is report runs as a dry run even
	// when named explicitly: report is the owner's choice.
	dry := req.DryRun || (s.Destructive && s.Policy == PolicyReport)
	taskCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := r.now()
	res := safeRun(taskCtx, t, dry)
	end := r.now()
	if !res.OK && taskCtx.Err() != nil && ctx.Err() == nil {
		res.Summary = fmt.Sprintf("timeout after %v: %s", timeout, res.Summary)
	}
	run := Run{
		Task: s.Name, Trigger: req.Trigger, Holder: r.Holder,
		Started: start, Finished: end, DryRun: dry,
		Outcome: OutcomeOK, Summary: res.Summary, Removed: res.Removed, Reclaimed: res.Reclaimed,
	}
	if !res.OK {
		run.Outcome = OutcomeFailed
		if res.Err != nil && run.Summary == "" {
			run.Summary = res.Err.Error()
		}
	}
	if res.Details != nil || len(res.Warnings) > 0 {
		run.Details = encodeDetails(res)
	}
	r.logf("housekeeping: task=%s outcome=%s dry_run=%v duration=%v %s",
		s.Name, run.Outcome, dry, run.Duration().Round(time.Millisecond), run.Summary)
	return TaskRun{Spec: s, Run: run, Result: res}
}

func encodeDetails(res Result) json.RawMessage {
	b, err := json.Marshal(struct {
		Warnings []string `json:"warnings,omitempty"`
		Details  any      `json:"details,omitempty"`
	}{res.Warnings, res.Details})
	if err != nil {
		b, _ = json.Marshal(map[string]string{"error": "details not encodable: " + err.Error()})
	}
	return b
}

// safeRun runs t, turning a panic into a failed result.
func safeRun(ctx context.Context, t Task, dry bool) (res Result) {
	defer func() {
		if p := recover(); p != nil {
			res = Result{OK: false, Summary: fmt.Sprintf("panic: %v", p), Err: fmt.Errorf("panic: %v\n%s", p, debug.Stack())}
		}
	}()
	return t.Run(ctx, dry)
}

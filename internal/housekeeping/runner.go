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
// window, a CLI run waiting for the lease). The remaining tasks stay due and
// run at the next tick.
type Gate func(now time.Time) (stop string)

// ErrBusy is returned when a run is already in progress in this process.
var ErrBusy = errors.New("housekeeping: a run is already in progress")

// ErrRefused is returned when a request asks for something the rules forbid
// (deleting with a task whose policy is off or report, deleting from the
// agent's tool shell).
var ErrRefused = errors.New("housekeeping: refused")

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
	// Logf, when set, gets one line per task and every lease problem.
	Logf func(format string, args ...any)
	// Audit receives every deletion a task reports (nil: deletions are
	// logged through Logf only).
	Audit *DeletionLog

	// leaseTTL and renewEvery override LeaseTTL and LeaseTTL/3 (tests).
	leaseTTL, renewEvery time.Duration

	mu sync.Mutex
}

// Request says what to run.
type Request struct {
	Trigger Trigger
	// Tasks names tasks to run now whatever their schedule (in this
	// order). Empty means every due task in registry order.
	Tasks []string
	// IncludeLegacy lets a due-task run include Legacy tasks (the CLI);
	// the in-process scheduler leaves it false.
	IncludeLegacy bool
	// DryRun asks every task for a plan only. Dry runs take no lease and
	// record nothing: they change nothing, gateway.db included.
	DryRun bool
	// Apply lets a named destructive (non-legacy) task delete. Without it
	// a named destructive task runs as a dry run. It is refused for a task
	// whose policy is off or report, and from the agent's tool shell.
	Apply bool
	// ToolShell is true when the caller runs inside the agent's Bash tool
	// (CONDUIT_TOOL_SHELL): destructive tasks then never delete.
	ToolShell bool
	// OwnerCommand marks an explicit owner command (`conduit token prune
	// --yes`): with Apply, a named destructive task may delete whatever
	// its policy (the policy gates automatic deletion). Never from the
	// tool shell.
	OwnerCommand bool
	// Host is the process asking (HostGateway or HostCLI): due runs skip
	// tasks bound to the other one, and naming one is refused.
	Host string
	// Only, for a due run, limits it to these tasks (the gateway's daily
	// sweeps run this way whether or not the scheduler is on).
	Only []string
	Gate Gate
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
	// NotRun lists tasks the run meant to run but did not reach (it
	// stopped early: see Stopped).
	NotRun []string `json:"not_run,omitempty"`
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

func (r *Runner) ttl() time.Duration {
	if r.leaseTTL > 0 {
		return r.leaseTTL
	}
	return LeaseTTL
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

// planned is one task of a run with how it runs.
type planned struct {
	task Task
	dry  bool
}

// plan resolves the tasks a request runs and how (dry or not), enforcing
// the deletion rules before anything runs.
func (r *Runner) plan(ctx context.Context, req Request) (tasks []planned, notDue []string, err error) {
	if len(req.Tasks) > 0 {
		for _, name := range req.Tasks {
			t, ok := r.Registry.Get(name)
			if !ok {
				return nil, nil, fmt.Errorf("housekeeping: unknown task %q (tasks: %v)", name, r.Registry.Names())
			}
			if h := t.Spec().Host; h != "" && req.Host != "" && h != req.Host {
				return nil, nil, fmt.Errorf("%w: task %s runs only in the %s", ErrRefused, name, hostName(h))
			}
			dry, err := namedDry(r.Spec(t), req)
			if err != nil {
				return nil, nil, err
			}
			tasks = append(tasks, planned{t, dry})
		}
		return tasks, nil, nil
	}
	if req.Apply {
		return nil, nil, fmt.Errorf("%w: --apply needs a task name", ErrRefused)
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
		if s.Host != "" && req.Host != "" && s.Host != req.Host {
			continue
		}
		if s.Manual || (len(req.Only) > 0 && !contains(req.Only, s.Name)) {
			continue
		}
		if !Due(s, states[s.Name], now) {
			if s.Policy != PolicyOff {
				notDue = append(notDue, s.Name)
			}
			continue
		}
		tasks = append(tasks, planned{t, dueDry(s, req)})
	}
	return tasks, notDue, nil
}

// dueDry decides whether a due task runs as a dry run: always under a dry
// run; any task whose policy is report (a report-only task changes
// nothing); a destructive (non-legacy) task whose policy is not on, or that
// runs from the agent's tool shell. Legacy tasks keep their old behaviour
// (their policy cannot be overridden).
func dueDry(s Spec, req Request) bool {
	switch {
	case req.DryRun, s.Policy == PolicyReport:
		return true
	case !s.Destructive || s.Legacy:
		return false
	}
	return s.Policy != PolicyOn || req.ToolShell
}

// namedDry decides how a task named in the request runs. Legacy tasks run
// as they always did. A task whose policy is report runs as a dry run. A
// destructive task deletes only with Apply, only when its policy is on and
// never from the agent's tool shell; without Apply it is a dry run. A
// non-destructive task whose policy is off still runs when named: naming it
// is the request.
func namedDry(s Spec, req Request) (bool, error) {
	switch {
	case req.DryRun:
		return true, nil
	case s.Legacy:
		return false, nil
	case !s.Destructive:
		return s.Policy == PolicyReport, nil
	case !req.Apply:
		return true, nil
	case req.ToolShell:
		return false, fmt.Errorf("%w: task %s deletes, and destructive housekeeping is never applied from the agent's tool shell (CONDUIT_TOOL_SHELL is set)", ErrRefused, s.Name)
	case req.OwnerCommand:
		return false, nil
	case s.Policy != PolicyOn:
		return false, fmt.Errorf("%w: task %s deletes and its policy is %q; set maintenance.scheduler.tasks.%s.policy to \"on\" in the config to let it delete",
			ErrRefused, s.Name, s.Policy, s.Name)
	}
	return false, nil
}

func hostName(h string) string {
	if h == HostGateway {
		return "gateway (it needs the gateway's in-memory state)"
	}
	return "`conduit maintenance` CLI"
}

// Run runs the request's tasks under the lease. It returns ErrBusy when
// this process already runs, a *LeaseHeldError when another holds the
// lease, ErrRefused for a forbidden request, and otherwise a RunReport
// (task failures are in the report, not the error).
func (r *Runner) Run(ctx context.Context, req Request) (*RunReport, error) {
	if !r.mu.TryLock() {
		// A named request that may wait for the lease (the REM job) also
		// waits for this process's current run, within the same bound.
		if len(req.Tasks) == 0 || req.LeaseWait <= 0 || !r.waitLock(ctx, req.LeaseWait) {
			return nil, ErrBusy
		}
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

	// leaseCtx ends when the lease is lost. It interrupts housekeeping
	// tasks, never a legacy task mid-way (session cleanup, VACUUM): those
	// finish and the run stops before the next task.
	leaseCtx, leaseLost := context.WithCancel(context.Background())
	defer leaseLost()
	if r.Lease != nil && !req.DryRun {
		poll := min(max(req.LeaseWait/10, 10*time.Millisecond), 5*time.Second)
		if err := AcquireWait(ctx, r.Lease, r.Holder, r.ttl(), req.LeaseWait, poll, r.now); err != nil {
			return nil, err
		}
		stopRenew := r.renew(leaseCtx, leaseLost, r.now().Add(r.ttl()))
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
	budgetCtx, budgetCancel := context.WithTimeout(ctx, budget)
	defer budgetCancel()

	for i, p := range tasks {
		stop := ""
		if req.Gate != nil {
			stop = req.Gate(r.now())
		}
		own := p.task.Spec().OwnBudget
		switch {
		case stop != "":
		case leaseCtx.Err() != nil:
			stop = "lease lost"
		case ctx.Err() != nil:
			stop = "cancelled"
		case budgetCtx.Err() != nil && !own:
			// The shared budget is spent: this task is not run, but an
			// own-budget task later in the run still is.
			rep.Stopped = "run budget exhausted"
			rep.NotRun = append(rep.NotRun, p.task.Spec().Name)
			continue
		}
		if stop != "" {
			rep.Stopped = stop
			for _, rest := range tasks[i:] {
				rep.NotRun = append(rep.NotRun, rest.task.Spec().Name)
			}
			break
		}
		runCtx := budgetCtx
		if own {
			runCtx = ctx
		}
		r.record(rep, r.runPlanned(runCtx, leaseCtx, p, req), req)
	}
	rep.Finished = r.now()
	return rep, nil
}

// runPlanned runs p. A housekeeping task is cancelled when the lease is
// lost; a legacy task is not (see Run).
func (r *Runner) runPlanned(budgetCtx, leaseCtx context.Context, p planned, req Request) TaskRun {
	if p.task.Spec().Legacy {
		return r.runOne(budgetCtx, p, req)
	}
	taskCtx, cancel := context.WithCancel(budgetCtx)
	defer cancel()
	unhook := context.AfterFunc(leaseCtx, cancel)
	defer unhook()
	return r.runOne(taskCtx, p, req)
}

// record adds tr to the report and, unless dry, to the history (with a
// fresh context so a cancelled run still leaves its last row).
func (r *Runner) record(rep *RunReport, tr TaskRun, req Request) {
	rep.Runs = append(rep.Runs, tr)
	if req.DryRun || r.History == nil {
		return
	}
	recCtx, recCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer recCancel()
	if err := r.History.Record(recCtx, tr.Run); err != nil {
		r.logf("housekeeping: record %s: %v", tr.Run.Task, err)
	}
}

// renewMargin is how long before expiry renewal gives up and the run
// stops: min(30 s, TTL/10).
func renewMargin(ttl time.Duration) time.Duration {
	if m := ttl / 10; m < 30*time.Second {
		return m
	}
	return 30 * time.Second
}

// renew keeps the lease alive every TTL/3 until stopped. A renewal that
// fails for a transient reason (busy, locked, a timeout on the statement)
// is retried with a short backoff until shortly before the lease expires;
// only a lost lease (another holder, or expired) or running out of time
// calls lost. Every failure is logged.
func (r *Runner) renew(ctx context.Context, lost context.CancelFunc, expires time.Time) (stop func()) {
	ttl := r.ttl()
	every := r.renewEvery
	if every <= 0 {
		every = ttl / 3
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	wait := func(d time.Duration) bool {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-done:
			return false
		case <-ctx.Done():
			return false
		case <-t.C:
			return true
		}
	}
	go func() {
		defer wg.Done()
		for wait(every) {
			backoff := min(max(every/30, time.Millisecond), time.Second)
			for {
				rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				err := r.Lease.Renew(rctx, r.Holder, r.now(), ttl)
				cancel()
				if err == nil {
					expires = r.now().Add(ttl)
					break
				}
				if errors.Is(err, ErrLeaseHeld) {
					r.logf("housekeeping: lease lost (%v); stopping the run", err)
					lost()
					return
				}
				if !r.now().Add(backoff).Before(expires.Add(-renewMargin(ttl))) {
					r.logf("housekeeping: lease renewal failing until expiry (%v); stopping the run", err)
					lost()
					return
				}
				r.logf("housekeeping: lease renewal failed, retrying in %v: %v", backoff, err)
				if !wait(backoff) {
					return
				}
				backoff = min(backoff*2, 15*time.Second)
			}
		}
	}()
	return func() { close(done); wg.Wait() }
}

// runOne runs one planned task with its timeout and turns the result into
// a Run.
func (r *Runner) runOne(ctx context.Context, p planned, req Request) TaskRun {
	s := r.Spec(p.task)
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = r.TaskTimeout
	}
	if timeout <= 0 {
		timeout = DefaultTaskTimeout
	}
	taskCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := r.now()
	res := safeRun(taskCtx, p.task, p.dry)
	end := r.now()
	if !res.OK && taskCtx.Err() != nil && ctx.Err() == nil {
		res.Summary = fmt.Sprintf("timeout after %v: %s", timeout, res.Summary)
	}
	run := Run{
		Task: s.Name, Trigger: req.Trigger, Holder: r.Holder,
		Started: start, Finished: end, DryRun: p.dry,
		Outcome: OutcomeOK, Summary: res.Summary, Removed: res.Removed, Reclaimed: res.Reclaimed,
		Warnings: res.Warnings,
	}
	if !res.OK {
		run.Outcome = OutcomeFailed
		if res.Err != nil && run.Summary == "" {
			run.Summary = res.Err.Error()
		}
	}
	if res.RanDry {
		run.DryRun = true
	}
	if p.dry || res.RanDry {
		res.Deleted = nil // a dry run deletes nothing, whatever it says
	}
	deleted := 0
	for _, d := range res.Deleted {
		deleted += len(d.IDs)
	}
	if run.Removed == 0 {
		run.Removed = deleted
	}
	if res.Details != nil || len(res.Warnings) > 0 {
		run.Details = encodeDetails(res)
	}
	if deleted > 0 {
		if r.Audit == nil {
			r.logf("housekeeping: task=%s deleted %d item(s); no deletion audit configured", s.Name, deleted)
		} else if err := r.Audit.Write(run, res.Deleted); err != nil {
			r.logf("housekeeping: task=%s deletion audit: %v", s.Name, err)
			run.Warnings = append(run.Warnings, "deletion audit not written: "+err.Error())
		}
	}
	r.logf("housekeeping: task=%s outcome=%s dry_run=%v duration=%v %s",
		s.Name, run.Outcome, p.dry, run.Duration().Round(time.Millisecond), run.Summary)
	for _, w := range res.Warnings {
		r.logf("housekeeping: task=%s warning: %s", s.Name, w)
	}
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

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// waitLock tries to take r.mu until wait passes or ctx ends.
func (r *Runner) waitLock(ctx context.Context, wait time.Duration) bool {
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		if r.mu.TryLock() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-deadline.C:
			return false
		case <-tick.C:
		}
	}
}

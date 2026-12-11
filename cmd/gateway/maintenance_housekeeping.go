package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"conduit/internal/config"
	"conduit/internal/housekeeping"
	"conduit/internal/maintenance"

	"github.com/spf13/cobra"
)

// `conduit maintenance` on top of internal/housekeeping: every task, the
// existing ones included, runs through one housekeeping.Runner, so the CLI
// and the gateway's in-process scheduler share the lease and the run
// history in gateway.db. The existing tasks keep their behaviour: they run
// on every `run`, deletion and dry run as before.

var maintenanceReportCmd = &cobra.Command{
	Use:   "report",
	Short: "Sizes, growth, last runs, plans and warnings for every store",
	Long: `Report on every database and file family housekeeping looks after: sizes,
row counts, WAL size, reclaimable free pages, growth since the last recorded
inventory, the last run and outcome of every task, what the deleting tasks
would remove now (dry-run plans), disk space and warnings.

Read-only: it measures and plans, and changes nothing (not even the run
history). Members' databases appear as one folded member_brains entry, never by id.
--summary prints only the tile-sized summary.`,
	Example: `  conduit maintenance report
  conduit maintenance report --json
  conduit maintenance report --summary --json`,
	RunE: showMaintenanceReport,
}

var (
	maintenanceLeaseWait time.Duration
	maintenanceFull      bool
	maintenanceSummary   bool
	maintenanceStrict    bool
	maintenanceApply     bool
)

func init() {
	maintenanceCmd.AddCommand(maintenanceReportCmd)
	for _, c := range []*cobra.Command{maintenanceRunCmd, maintenanceRunTaskCmd} {
		c.Flags().DurationVar(&maintenanceLeaseWait, "lease-wait", 0,
			"How long to wait while the gateway's scheduler (or another run) holds the housekeeping lease (default: the larger of 15m and maintenance.scheduler.task_timeout + 5m)")
	}
	maintenanceRunCmd.Flags().BoolVar(&maintenanceStrict, "strict", false, "Exit non-zero when a housekeeping task (inventory, db_optimize, fts_optimize, db_integrity) fails, not only an existing one")
	maintenanceRunTaskCmd.Flags().BoolVar(&maintenanceFull, "full", false, "db_integrity: full integrity_check instead of quick_check")
	maintenanceRunTaskCmd.Flags().BoolVar(&maintenanceApply, "apply", false, "Let a destructive housekeeping task delete (refused when its policy is not on, and from the agent's shell); without it such a task is a dry run")
	maintenanceReportCmd.Flags().BoolVar(&maintenanceSummary, "summary", false, "Print only the summary")
}

// cliRunTimeout bounds the existing tasks of one run, as before the
// housekeeping runner existed (they had one 30-minute context).
const cliRunTimeout = maintenance.LegacyTaskTimeout

// leaseWait is --lease-wait, or the default: long enough for the
// scheduler's current task to finish (it stops before its next one when it
// sees this run waiting) and at least 15 minutes (a crashed holder's lease
// expires after 10).
func leaseWait(env *maintenanceEnv) time.Duration {
	if maintenanceLeaseWait > 0 {
		return maintenanceLeaseWait
	}
	wait := 15 * time.Minute
	if env.cfg != nil {
		if tt := env.cfg.Maintenance.Scheduler.TaskTimeout.Duration(); tt+5*time.Minute > wait {
			wait = tt + 5*time.Minute
		}
	}
	return wait
}

// legacyTask adapts a maintenance.Task to the housekeeping registry. It
// keeps the task's own TaskResult so the existing output is unchanged.
type legacyTask struct {
	t    maintenance.Task
	last maintenance.TaskResult
	ran  time.Time
}

func (l *legacyTask) Spec() housekeeping.Spec {
	return maintenance.LegacySpec(l.t.Name(), l.t.Description(), l.t.IsDestructive())
}

// Run executes the task. Its dry run comes from the maintenance config
// (--dry-run sets it), so dryRun is already applied.
func (l *legacyTask) Run(ctx context.Context, _ bool) housekeeping.Result {
	l.ran = time.Now()
	res := l.t.Execute(ctx)
	res.Duration = time.Since(l.ran)
	l.last = res
	out := housekeeping.Result{OK: res.Success, Summary: res.Message, Reclaimed: res.SpaceReclaimed, Err: res.Error, Details: res.Details}
	if l.t.IsDestructive() && !maintenanceDryRun {
		out.Removed = res.RecordsProcessed
	}
	if out.Summary == "" && res.Error != nil {
		out.Summary = res.Error.Error()
	}
	return out
}

// openMaintenanceTasks opens the gateway database and builds the existing
// tasks on it.
func openMaintenanceTasks(env *maintenanceEnv) (*sql.DB, []*legacyTask, func(), error) {
	db, err := initDatabase(env.dbPath)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to initialize database: %w", err)
	}
	tasks, closeTasks := buildLegacyTasks(env, db)
	return db, tasks, func() { closeTasks(); db.Close() }, nil
}

// buildLegacyTasks builds the existing tasks in their run order:
// session_cleanup, thread_retention, fts_rebuild (after cleanup, before
// VACUUM, so pages it frees are reclaimed in the same run),
// database_maintenance. The returned func closes the search index the
// cleanup task opened.
func buildLegacyTasks(env *maintenanceEnv, db *sql.DB) ([]*legacyTask, func()) {
	logger := maintenanceLogger()
	var closers []func()
	closeAll := func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}
	sessionTask := maintenance.NewSessionCleanupTask(db, env.dbPath, env.mcfg.Sessions, logger)
	if !env.mcfg.Sessions.DryRun {
		if sdb := openSearchIndex(env); sdb != nil {
			sessionTask.SetSearchDB(sdb)
			closers = append(closers, func() { sdb.Close() })
		}
	}
	return []*legacyTask{
		{t: sessionTask},
		{t: newThreadRetentionTask(env, db, &closers)},
		{t: maintenance.NewFTSRebuildTask(db, env.mcfg.Database, logger)},
		{t: maintenance.NewDatabaseMaintenanceTask(db, env.dbPath, env.mcfg.Database, logger)},
	}, closeAll
}

func (env *maintenanceEnv) housekeeping(db *sql.DB) maintenance.HousekeepingEnv {
	return maintenance.HousekeepingEnv{Cfg: env.cfg, DBPath: env.dbPath, DB: db, BackupDir: env.mcfg.Sessions.BackupDir,
		ConfigPath: env.configPath}
}

// maintenanceOutcome is what a `run` or `run-task` did, for the output
// and the exit status.
type maintenanceOutcome struct {
	order    []string
	status   map[string]maintenance.TaskStatus
	notRun   []string
	stopped  string
	required map[string]bool // a failure or a skip of these fails the command
	warnings []string
}

// runHousekeeping runs names (nil = everything due, the existing tasks
// always) under the lease and returns the results in the existing status
// shape.
func runHousekeeping(env *maintenanceEnv, names []string) (*maintenanceOutcome, error) {
	db, legacy, cleanup, err := openMaintenanceTasks(env)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	pre := make([]housekeeping.Task, len(legacy))
	for i, l := range legacy {
		pre[i] = l
	}
	// The gateway's own tasks, listed (they run only in the gateway).
	pre = append(pre, maintenance.GatewayTaskStubs()...)
	wait := leaseWait(env)
	// Own-budget tasks (backup_create) run past the shared budget.
	ctx, cancel := context.WithTimeout(context.Background(), cliRunTimeout+maintenance.BackupCreateTimeout+wait+time.Minute)
	defer cancel()
	hk := env.housekeeping(db)
	hk.Logf = func(format string, args ...any) { fmt.Fprintf(os.Stderr, "Warning: "+format+"\n", args...) }
	// The CLI cannot see the gateway's turns: human session retention
	// deletes from here only while no gateway runs.
	hk.GatewayRunning = gatewayRunning
	if env.cfg != nil && !env.cfg.Maintenance.Housekeeping.CLITasksOn() {
		hk.NoPhaseA = true
	}
	runner, closeRunner, err := maintenance.NewHousekeepingRunner(ctx, hk, housekeeping.HolderID("cli"), !maintenanceDryRun, pre...)
	defer closeRunner()
	if err != nil {
		return nil, err
	}
	// The CLI's budget is the one the existing tasks always had;
	// maintenance.scheduler.run_budget is the in-process scheduler's.
	runner.Budget = cliRunTimeout
	logger := maintenanceLogger()
	runner.Logf = logger.Printf
	if maintenanceFull {
		if t, ok := runner.Registry.Get("db_integrity"); ok {
			if it, ok := t.(*housekeeping.IntegrityTask); ok {
				it.Full = true
			}
		}
	}
	rep, err := runner.Run(ctx, housekeeping.Request{
		Trigger: housekeeping.TriggerCLI, Tasks: names, IncludeLegacy: true,
		DryRun: maintenanceDryRun, LeaseWait: wait,
		Apply: maintenanceApply, ToolShell: os.Getenv(config.ToolShellEnv) != "",
		Host: housekeeping.HostCLI,
	})
	if err != nil {
		var held *housekeeping.LeaseHeldError
		switch {
		case errors.As(err, &held):
			return nil, fmt.Errorf("%w (waited %v; another `conduit maintenance` run or the gateway's housekeeping scheduler is running)", err, wait)
		case strings.Contains(err.Error(), "unknown task"):
			return nil, fmt.Errorf("failed to run maintenance task %s (tasks: %s)", strings.Join(names, ", "), strings.Join(runner.Registry.Names(), ", "))
		}
		return nil, err
	}
	res := &maintenanceOutcome{
		status: make(map[string]maintenance.TaskStatus, len(rep.Runs)), notRun: rep.NotRun, stopped: rep.Stopped,
		required: map[string]bool{},
	}
	byName := map[string]*legacyTask{}
	for _, l := range legacy {
		byName[l.t.Name()] = l
	}
	switch {
	case len(names) > 0:
		for _, n := range names {
			res.required[n] = true
		}
	case maintenanceStrict:
		for _, n := range runner.Registry.Names() {
			res.required[n] = true
		}
	default:
		for n := range byName {
			res.required[n] = true
		}
	}
	for _, tr := range rep.Runs {
		name := tr.Spec.Name
		res.order = append(res.order, name)
		st := maintenance.TaskStatus{Name: name, Description: tr.Spec.Description, LastRun: tr.Run.Started, Enabled: true}
		if l, ok := byName[name]; ok {
			st.LastResult = l.last
		} else {
			st.LastResult = maintenance.TaskResult{
				Success: tr.Result.OK, Duration: tr.Run.Duration(), Message: tr.Run.Summary,
				SpaceReclaimed: tr.Result.Reclaimed, Error: tr.Result.Err, Details: tr.Result.Details,
			}
		}
		if !tr.Result.OK && st.LastResult.Success {
			// The runner judged it failed (timeout, panic).
			st.LastResult.Success, st.LastResult.Message = false, tr.Run.Summary
		}
		res.status[name] = st
		for _, w := range tr.Result.Warnings {
			res.warnings = append(res.warnings, name+": "+w)
		}
	}
	return res, nil
}

// showMaintenanceReport prints the housekeeping report. Read-only.
func showMaintenanceReport(cmd *cobra.Command, args []string) error {
	env, err := loadMaintenanceEnv()
	if err != nil {
		return fmt.Errorf("failed to load maintenance configuration: %w", err)
	}
	db, err := initDatabase(env.dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	// The registry with the existing tasks too, so their last runs show;
	// built with record=false: no lease, no writes.
	hk := env.housekeeping(db)
	dryEnv := *env
	dryEnv.mcfg.Sessions.DryRun, dryEnv.mcfg.Database.DryRun = true, true
	legacy, closeTasks := buildLegacyTasks(&dryEnv, db)
	defer closeTasks()
	pre := make([]housekeeping.Task, len(legacy))
	for i, l := range legacy {
		pre[i] = l
	}
	// The gateway's own tasks, listed (they run only in the gateway).
	pre = append(pre, maintenance.GatewayTaskStubs()...)
	if env.cfg != nil && !env.cfg.Maintenance.Housekeeping.CLITasksOn() {
		hk.NoPhaseA = true
	}
	runner, closeRunner, err := maintenance.NewHousekeepingRunner(ctx, hk, housekeeping.HolderID("cli"), false, pre...)
	defer closeRunner()
	if err != nil {
		return err
	}
	sched := housekeeping.SchedulerInfo{}
	if env.cfg != nil && env.cfg.Maintenance.Scheduler.Enabled {
		sched.Enabled = true
		if w, err := maintenance.SchedulerWindow(env.cfg); err == nil {
			sched.Window = w.String()
		}
	}
	rep := maintenance.BuildHousekeepingReport(ctx, hk, maintenance.ReportInput{Runner: runner, Scheduler: sched})
	rep.Plans = maintenancePlans(ctx, env, db)

	if maintenanceSummary {
		if maintenanceJSONOutput {
			return json.NewEncoder(os.Stdout).Encode(rep.Summary)
		}
		fmt.Printf("%s: %s\n", strings.ToUpper(rep.Summary.State), rep.Summary.Headline)
		return nil
	}
	if maintenanceJSONOutput {
		return json.NewEncoder(os.Stdout).Encode(rep)
	}
	printHousekeepingReport(os.Stdout, rep)
	return nil
}

// maintenancePlans is what the deleting tasks would do now: the same plans
// `status` shows (session cleanup, backup rotation, messages_fts drift).
func maintenancePlans(ctx context.Context, env *maintenanceEnv, db *sql.DB) map[string]any {
	plans := map[string]any{}
	if rep, err := maintenance.PlanPrune(ctx, db, maintenance.RetentionPolicy{
		RetentionDays:    env.mcfg.Sessions.RetentionDays,
		PrunablePrefixes: env.mcfg.Sessions.PrunablePrefixes,
	}, time.Now()); err == nil {
		plans["session_cleanup"] = map[string]any{
			"enabled": env.mcfg.Sessions.CleanupEnabled, "sessions": rep.PruneSessions, "messages": rep.PruneMessages,
			"retention_days": rep.RetentionDays,
		}
	}
	if rot, err := maintenance.PlanBackupRotation(env.dbPath, env.mcfg.Sessions.BackupDir, env.mcfg.Sessions.KeepBackups, 1); err == nil {
		plans["backup_rotation"] = map[string]any{"keep": env.mcfg.Sessions.KeepBackups, "would_remove_after_next_backup": len(rot.Removed)}
	}
	if fts, err := maintenance.PlanFTSRepair(ctx, db); err == nil && fts != nil {
		plans["fts_rebuild"] = map[string]any{"in_sync": fts.InSync(), "summary": fts.Summary()}
	}
	if env.cfg != nil && env.cfg.Maintenance.Backups.Enabled() {
		// What backup_rotate would delete now (a dry run: reads only).
		bt := &maintenance.BackupTasks{ConfigPath: env.configPath, Cfg: env.cfg.Maintenance.Backups}
		res := bt.Tasks()[1].Run(ctx, true)
		plans["backup_rotate"] = map[string]any{"ok": res.OK, "summary": res.Summary, "details": res.Details, "warnings": res.Warnings}
	}
	return plans
}

func printHousekeepingReport(out io.Writer, rep *housekeeping.Report) {
	fmt.Fprintf(out, "Housekeeping report (%s UTC)\n", rep.GeneratedAt.Format("2006-01-02 15:04:05"))
	fmt.Fprintf(out, "Status: %s: %s\n", strings.ToUpper(rep.Summary.State), rep.Summary.Headline)
	if rep.Scheduler.Enabled {
		fmt.Fprintf(out, "In-process scheduler: on (window %s)\n", rep.Scheduler.Window)
	} else {
		fmt.Fprintln(out, "In-process scheduler: off (maintenance.scheduler.enabled)")
	}
	if l := rep.Scheduler.Lease; l != nil {
		fmt.Fprintf(out, "Lease: held by %s until %s\n", l.Holder, fmtTime(l.Expires))
	}

	fmt.Fprintln(out, "\nDatabases:")
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "  NAME\tSIZE\tWAL\tRECLAIMABLE\tAUTO_VACUUM\tROWS\tSTATE")
	for _, d := range rep.Inventory.Databases {
		state := "ok"
		switch {
		case d.Error != "":
			state = "error: " + d.Error
		case !d.Present:
			state = "not present"
		}
		var rows int64
		for _, t := range d.Tables {
			rows += t.Rows
		}
		av := d.AutoVacuum
		if av == "" {
			av = "-"
		}
		fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\t%d\t%s\n", d.Name, housekeeping.HumanBytes(d.Bytes), housekeeping.HumanBytes(d.WALBytes),
			housekeeping.HumanBytes(d.Reclaimable), av, rows, state)
	}
	w.Flush()

	fmt.Fprintln(out, "\nFiles:")
	w = tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "  NAME\tFILES\tSIZE\tOLDEST (UTC)\tNEWEST (UTC)")
	for _, f := range rep.Inventory.Files {
		fmt.Fprintf(w, "  %s\t%d\t%s\t%s\t%s\n", f.Name, f.Files, housekeeping.HumanBytes(f.Bytes), fmtTime(f.Oldest), fmtTime(f.Newest))
	}
	w.Flush()

	if rep.PreviousAt != nil {
		fmt.Fprintf(out, "\nGrowth since %s UTC:", fmtTime(*rep.PreviousAt))
		if len(rep.Growth) == 0 {
			fmt.Fprint(out, " none")
		}
		fmt.Fprintln(out)
		for _, g := range rep.Growth {
			fmt.Fprintf(out, "  %s %s\n", g.Name, housekeeping.HumanBytes(g.Bytes))
		}
	} else {
		fmt.Fprintln(out, "\nGrowth: no earlier inventory recorded yet (the inventory task records one).")
	}

	fmt.Fprintln(out, "\nTasks:")
	w = tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "  TASK\tDELETES\tEVERY\tPOLICY\tLAST RUN (UTC)\tOUTCOME\tDURATION\tNEXT DUE")
	for _, t := range rep.Tasks {
		every := "each run"
		if t.Spec.Every > 0 {
			every = t.Spec.Every.String()
		}
		last, outcome, dur, next := "-", "-", "-", "now"
		if t.LastRun != nil {
			last, outcome, dur = fmtTime(t.LastRun.Started), string(t.LastRun.Outcome), t.LastRun.Duration().Round(time.Millisecond).String()
		}
		if t.NextDue != nil && !t.Due {
			next = fmtTime(*t.NextDue)
		}
		if t.Spec.Policy == housekeeping.PolicyOff {
			next = "off"
		}
		fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", t.Spec.Name, yesNo(t.Spec.Destructive), every, t.Spec.Policy, last, outcome, dur, next)
	}
	w.Flush()

	if len(rep.Plans) > 0 {
		fmt.Fprintln(out, "\nWould remove now (dry-run plans):")
		keys := make([]string, 0, len(rep.Plans))
		for k := range rep.Plans {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			b, _ := json.Marshal(rep.Plans[k])
			fmt.Fprintf(out, "  %s: %s\n", k, b)
		}
	}
	printRetention(out, rep.Retention)
	if d := rep.Disk; d.TotalBytes > 0 {
		fmt.Fprintf(out, "\nDisk (%s): %s free of %s (%.1f%%)\n", d.Path, housekeeping.HumanBytes(int64(d.FreeBytes)), housekeeping.HumanBytes(int64(d.TotalBytes)), d.FreePct)
	}
	fmt.Fprintf(out, "\nWarnings: %d\n", len(rep.Warnings))
	for _, wn := range rep.Warnings {
		fmt.Fprintf(out, "  [%s] %s: %s\n", wn.Severity, wn.Subject, wn.Detail)
	}
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// printDBOutcomes lists a database task's result per database.
func printDBOutcomes(out io.Writer, outs []housekeeping.DBOutcome) {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for _, o := range outs {
		state := "ok"
		switch {
		case o.Skipped:
			state = "skipped"
		case !o.OK:
			state = "FAILED"
		}
		fmt.Fprintf(w, "  %s\t%s\t%s\n", o.Target, state, o.Detail)
	}
	w.Flush()
}

// printRetention lists what each retention task would delete now.
func printRetention(out io.Writer, plans []housekeeping.RetentionPlan) {
	if len(plans) == 0 {
		return
	}
	fmt.Fprintln(out, "\nRetention (what a run would delete now; deletes only with policy on):")
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "  TASK\tPOLICY\tAGE\tROWS\tWOULD DELETE\tKEPT\tOLDEST\tNOTE")
	for _, p := range plans {
		age := "-"
		switch {
		case p.Task == "thread_memos":
			age = "forever"
		case p.Days > 0:
			age = fmt.Sprintf("%dd", p.Days)
		case p.Configured && p.Task != maintenance.TaskHumanRetention:
			age = "forever"
		}
		oldest := "-"
		if p.Oldest != nil {
			oldest = fmt.Sprintf("%s (%dd)", fmtTime(*p.Oldest), p.OldestAgeDays)
		}
		note := p.Detail
		if p.Bytes > 0 {
			note = housekeeping.HumanBytes(p.Bytes) + "; " + note
		}
		if p.Error != "" {
			note = "error: " + p.Error
		}
		policy := string(p.Policy)
		if policy == "" {
			policy = "-"
		}
		fmt.Fprintf(w, "  %s\t%s\t%s\t%d\t%d\t%d\t%s\t%s\n", p.Task, policy, age, p.Rows, p.Eligible, p.Kept, oldest, note)
	}
	w.Flush()
}

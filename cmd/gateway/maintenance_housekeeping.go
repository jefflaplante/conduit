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
history). Members' stores are reported by size and row count only.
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
)

func init() {
	maintenanceCmd.AddCommand(maintenanceReportCmd)
	for _, c := range []*cobra.Command{maintenanceRunCmd, maintenanceRunTaskCmd} {
		c.Flags().DurationVar(&maintenanceLeaseWait, "lease-wait", 15*time.Minute,
			"How long to wait while the gateway's scheduler (or another run) holds the housekeeping lease")
	}
	maintenanceRunTaskCmd.Flags().BoolVar(&maintenanceFull, "full", false, "db_integrity: full integrity_check instead of quick_check")
	maintenanceReportCmd.Flags().BoolVar(&maintenanceSummary, "summary", false, "Print only the summary")
}

// cliRunTimeout bounds the existing tasks of one run, as before the
// housekeeping runner existed (they had one 30-minute context).
const cliRunTimeout = 30 * time.Minute

// legacyTouches says what each existing task touches, for the registry.
var legacyTouches = map[string][]string{
	"session_cleanup":      {"gateway.db automated sessions (cron_, heartbeat_, subagent_, test_)", "search.db rows of those sessions", "maintenance backups (rotation)"},
	"thread_retention":     {"nothing (reports archived threads past retention)"},
	"fts_rebuild":          {"gateway.db messages_fts"},
	"database_maintenance": {"gateway.db (VACUUM, ANALYZE)", "maintenance backups (rotation)"},
}

// legacyTask adapts a maintenance.Task to the housekeeping registry. It
// keeps the task's own TaskResult so the existing output is unchanged.
type legacyTask struct {
	t    maintenance.Task
	last maintenance.TaskResult
	ran  time.Time
}

func (l *legacyTask) Spec() housekeeping.Spec {
	return housekeeping.Spec{
		Name: l.t.Name(), Description: l.t.Description(), Touches: legacyTouches[l.t.Name()],
		Destructive: l.t.IsDestructive(), DryRun: true, Policy: housekeeping.PolicyOn,
		Legacy: true, Timeout: cliRunTimeout,
	}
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
	closeAll := func() {}
	sessionTask := maintenance.NewSessionCleanupTask(db, env.dbPath, env.mcfg.Sessions, logger)
	if !env.mcfg.Sessions.DryRun {
		if sdb := openSearchIndex(env); sdb != nil {
			sessionTask.SetSearchDB(sdb)
			closeAll = func() { sdb.Close() }
		}
	}
	return []*legacyTask{
		{t: sessionTask},
		{t: &threadRetentionTask{db: db, policy: threadPolicy(env.cfg), now: time.Now}},
		{t: maintenance.NewFTSRebuildTask(db, env.mcfg.Database, logger)},
		{t: maintenance.NewDatabaseMaintenanceTask(db, env.dbPath, env.mcfg.Database, logger)},
	}, closeAll
}

func (env *maintenanceEnv) housekeeping(db *sql.DB) maintenance.HousekeepingEnv {
	return maintenance.HousekeepingEnv{Cfg: env.cfg, DBPath: env.dbPath, DB: db, BackupDir: env.mcfg.Sessions.BackupDir}
}

// runHousekeeping runs names (nil = everything due, the existing tasks
// always) under the lease and returns the runner's report plus the
// results in the existing status shape, for displayMaintenanceResults.
func runHousekeeping(env *maintenanceEnv, names []string) ([]string, map[string]maintenance.TaskStatus, error) {
	db, legacy, cleanup, err := openMaintenanceTasks(env)
	if err != nil {
		return nil, nil, err
	}
	defer cleanup()
	pre := make([]housekeeping.Task, len(legacy))
	for i, l := range legacy {
		pre[i] = l
	}
	ctx, cancel := context.WithTimeout(context.Background(), cliRunTimeout+maintenanceLeaseWait+time.Minute)
	defer cancel()
	hk := env.housekeeping(db)
	runner, err := maintenance.NewHousekeepingRunner(ctx, hk, housekeeping.HolderID("cli"), !maintenanceDryRun, pre...)
	if err != nil {
		return nil, nil, err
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
		DryRun: maintenanceDryRun, LeaseWait: maintenanceLeaseWait,
	})
	if err != nil {
		var held *housekeeping.LeaseHeldError
		if errors.As(err, &held) {
			return nil, nil, fmt.Errorf("%w (waited %v; another `conduit maintenance` run or the gateway's housekeeping scheduler is running)", err, maintenanceLeaseWait)
		}
		if strings.Contains(err.Error(), "unknown task") {
			return nil, nil, fmt.Errorf("failed to run maintenance task %s (tasks: %s)", strings.Join(names, ", "), strings.Join(runner.Registry.Names(), ", "))
		}
		return nil, nil, err
	}
	byName := map[string]*legacyTask{}
	for _, l := range legacy {
		byName[l.t.Name()] = l
	}
	order := make([]string, 0, len(rep.Runs))
	status := make(map[string]maintenance.TaskStatus, len(rep.Runs))
	for _, tr := range rep.Runs {
		name := tr.Spec.Name
		order = append(order, name)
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
		status[name] = st
	}
	if rep.Stopped != "" {
		fmt.Fprintf(os.Stderr, "Warning: maintenance run stopped early: %s\n", rep.Stopped)
	}
	return order, status, nil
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
	runner, err := maintenance.NewHousekeepingRunner(ctx, hk, housekeeping.HolderID("cli"), false, pre...)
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
	fmt.Fprintln(w, "  NAME\tSIZE\tWAL\tRECLAIMABLE\tROWS\tSTATE")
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
		fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%d\t%s\n", d.Name, housekeeping.HumanBytes(d.Bytes), housekeeping.HumanBytes(d.WALBytes),
			housekeeping.HumanBytes(d.Reclaimable), rows, state)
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

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"conduit/internal/auth"
	"conduit/internal/config"
	"conduit/internal/database"
	"conduit/internal/housekeeping"
	"conduit/internal/maintenance"
	"conduit/internal/searchdb"
	"conduit/internal/threads"

	"github.com/spf13/cobra"
)

var maintenanceCmd = &cobra.Command{
	Use:   "maintenance",
	Short: "Database maintenance operations",
	Long: `Run housekeeping tasks (session cleanup, search index repair, database
optimization, FTS5 merge, integrity checks) on demand, and report on every
store ('report').

Session cleanup deletes only automated sessions (key prefixes cron_,
heartbeat_, subagent_, test_ by default; see maintenance.prunable_prefixes)
whose last activity is older than the retention window, together with their
messages. Telegram and TUI sessions, and any other prefix, are never deleted.

The database is database.path from --config, or --database. It is safe to run
while the gateway is running: deletes go in short batched transactions.

Run 'conduit maintenance run' from a system timer (cron, systemd) to run
maintenance periodically. The gateway can run the non-destructive tasks
itself (maintenance.scheduler.enabled); both take the same lease in the
database, so they never run at the same time, and both record every run
(see 'conduit maintenance report'). See docs/housekeeping.md.`,
}

var maintenanceRunCmd = &cobra.Command{
	Use:   "run",
	Short: "Run maintenance tasks immediately",
	Long: `Execute the maintenance tasks: session_cleanup, thread_retention,
fts_rebuild and database_maintenance on every run, then the housekeeping tasks
that are due (inventory daily, db_optimize daily, fts_optimize weekly,
db_integrity weekly; see maintenance.scheduler.tasks). Before deleting
anything a VACUUM INTO backup (0600) is written next to the database unless
--no-backup is given. Use --dry-run to see exactly what would be deleted; a
dry run records nothing.

The run takes the housekeeping lease in the database; while the gateway's
scheduler holds it, the run waits up to --lease-wait and then fails.`,
	Example: `  conduit maintenance run --dry-run
  conduit maintenance run
  conduit maintenance run --retention-days 14 --database /var/lib/conduit/gateway.db`,
	RunE: runMaintenanceTasks,
}

var maintenanceRunTaskCmd = &cobra.Command{
	Use:   "run-task [task-name]",
	Short: "Run a specific maintenance task",
	Long: `Execute a specific maintenance task by name, whether due or not:
session_cleanup, thread_retention, fts_rebuild, database_maintenance,
inventory, db_optimize, fts_optimize or db_integrity (--full for a full
integrity_check).

fts_rebuild repairs gateway.db's messages_fts search index: it deletes index
rows whose message is gone, has changed or is indexed twice, and indexes
messages that have no row. With --dry-run it only reports the counts.`,
	Example: `  conduit maintenance run-task fts_rebuild --dry-run
  conduit maintenance run-task fts_rebuild`,
	Args: cobra.ExactArgs(1),
	RunE: runSpecificMaintenanceTask,
}

var maintenanceStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show database size, sessions per prefix and what a run would prune",
	Long: `Show the database path and size, session and message counts per session-key
prefix, what 'maintenance run' would delete now, and whether the messages_fts
search index matches the messages table. Read-only. For every store, the run
history and warnings, see 'conduit maintenance report'.`,
	RunE: showMaintenanceStatus,
}

var maintenanceConfigCmd = &cobra.Command{
	Use:   "config",
	Short: "Show maintenance configuration",
	Long:  `Display the effective maintenance configuration (config file 'maintenance' section over built-in defaults).`,
	RunE:  showMaintenanceConfig,
}

// Command flags
var (
	maintenanceJSONOutput    bool
	maintenanceVerbose       bool
	maintenanceForce         bool
	maintenanceDryRun        bool
	maintenanceOffline       bool
	maintenanceNoBackup      bool
	maintenanceRetentionDays int
)

func init() {
	// Add maintenance subcommands
	maintenanceCmd.AddCommand(maintenanceRunCmd)
	maintenanceCmd.AddCommand(maintenanceRunTaskCmd)
	maintenanceCmd.AddCommand(maintenanceStatusCmd)
	maintenanceCmd.AddCommand(maintenanceConfigCmd)

	// Add flags
	maintenanceCmd.PersistentFlags().BoolVar(&maintenanceJSONOutput, "json", false, "Output results in JSON format")
	maintenanceCmd.PersistentFlags().BoolVar(&maintenanceVerbose, "verbose", false, "Verbose output")

	for _, c := range []*cobra.Command{maintenanceRunCmd, maintenanceRunTaskCmd} {
		// --force is a no-op kept for existing scripts: manual runs always
		// execute (conduit-3kgo; there is no maintenance window any more).
		c.Flags().BoolVar(&maintenanceForce, "force", false, "No effect (manual runs always execute)")
		_ = c.Flags().MarkDeprecated("force", "manual runs always execute; the flag has no effect")

		c.Flags().BoolVar(&maintenanceDryRun, "dry-run", false, "Report what would be deleted/optimised; change nothing")
		c.Flags().BoolVar(&maintenanceOffline, "offline", false, "thread_retention: delete from here (only with the gateway stopped); without it the task only plans")
		c.Flags().BoolVar(&maintenanceNoBackup, "no-backup", false, "Skip the VACUUM INTO backup before deleting or vacuuming")
	}
	for _, c := range []*cobra.Command{maintenanceRunCmd, maintenanceRunTaskCmd, maintenanceStatusCmd} {
		c.Flags().IntVar(&maintenanceRetentionDays, "retention-days", 0, "Override maintenance.retention_days (>= 1)")
	}

	// Add to root command
	rootCmd.AddCommand(maintenanceCmd)
}

// maintenanceEnv is what every maintenance subcommand resolves first.
type maintenanceEnv struct {
	cfg    *config.Config // nil when running on --database with no config file
	dbPath string
	// configPath is the loaded config file ("" when cfg is nil).
	configPath string
	mcfg       maintenance.Config
	source     string // where the maintenance settings came from
}

// loadMaintenanceEnv resolves the gateway database exactly like the server
// and the token/pairing CLIs (database.path from --config via
// auth.ResolveDatabasePath; an explicit global --database wins) and the
// effective maintenance settings.
func loadMaintenanceEnv() (*maintenanceEnv, error) {
	env := &maintenanceEnv{}
	dbOverride := rootCmd.PersistentFlags().Changed("database") && dbPath != ""
	cfg, err := loadExistingConfig(cfgFile)
	if err != nil {
		// With an explicit --database, a missing config file just means
		// built-in defaults; any other config error is fatal.
		if _, statErr := os.Stat(cfgFile); !dbOverride || !errors.Is(statErr, fs.ErrNotExist) {
			return nil, err
		}
		fmt.Fprintf(os.Stderr, "Warning: %v; using built-in maintenance defaults\n", err)
		cfg = nil
	}
	env.cfg = cfg
	if cfg != nil {
		env.configPath = cfgFile
	}
	switch {
	case dbOverride:
		env.dbPath = dbPath
		if cfg != nil {
			cfg.Database.Path = dbPath // derived paths (search.db) follow, as in the server
		}
	default:
		env.dbPath = auth.ResolveDatabasePath(cfg)
	}
	if env.dbPath == "" {
		return nil, fmt.Errorf("gateway config %q has no database.path; pass --database explicitly", cfgFile)
	}

	env.mcfg, env.source, err = loadMaintenanceConfig(cfg)
	if err != nil {
		return nil, err
	}
	return env, nil
}

// loadMaintenanceConfig returns the effective maintenance configuration: the
// built-in defaults, overlaid with the config file's optional "maintenance"
// section (conduit-2cxu), then the command-line flags.
func loadMaintenanceConfig(cfg *config.Config) (maintenance.Config, string, error) {
	m := maintenance.DefaultConfig()
	source := "built-in defaults"
	if cfg != nil {
		mc := cfg.Maintenance
		if mc.RetentionDays != 0 || len(mc.PrunablePrefixes) != 0 || mc.BatchSize != 0 || mc.BackupDir != "" || mc.KeepBackups != nil {
			source = "config file " + cfgFile + " (maintenance section) over built-in defaults"
		}
		if mc.RetentionDays > 0 {
			m.Sessions.RetentionDays = mc.RetentionDays
		}
		if mc.BatchSize > 0 {
			m.Sessions.BatchSize = mc.BatchSize
		}
		prefixes, err := config.NormalizePrunablePrefixes(mc.PrunablePrefixes)
		if err != nil {
			return m, "", err
		}
		m.Sessions.PrunablePrefixes = prefixes
		m.Sessions.BackupDir = mc.BackupDir
		m.Database.BackupDir = mc.BackupDir
		if mc.KeepBackups != nil && *mc.KeepBackups < 0 {
			return m, "", fmt.Errorf("maintenance.keep_backups must be >= 0 (got %d)", *mc.KeepBackups)
		}
		m.Sessions.KeepBackups = mc.EffectiveKeepBackups()
		m.Database.KeepBackups = mc.EffectiveKeepBackups()
	}

	if maintenanceRetentionDays != 0 {
		if maintenanceRetentionDays < 1 {
			return m, "", fmt.Errorf("--retention-days must be at least 1 (got %d)", maintenanceRetentionDays)
		}
		m.Sessions.RetentionDays = maintenanceRetentionDays
	}
	m.Sessions.DryRun = maintenanceDryRun
	m.Database.DryRun = maintenanceDryRun
	if maintenanceNoBackup {
		m.Sessions.BackupBeforePrune = false
		m.Database.BackupBeforeVacuum = false
	}
	return m, source, nil
}

// initDatabase opens the gateway database at path with the server's DSN
// (WAL, busy_timeout, foreign keys, IMMEDIATE transactions) and pool limits.
// It does not create a missing database or run migrations: it must be an
// existing gateway.db.
func initDatabase(path string) (*sql.DB, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("database %s: %w (use --config or --database to point at the gateway's database)", path, err)
	}
	db, err := sql.Open("sqlite", database.BuildDSN(path))
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('sessions', 'messages')`).Scan(&n); err != nil || n != 2 {
		db.Close()
		if err == nil {
			err = errors.New("no sessions/messages tables")
		}
		return nil, fmt.Errorf("%s is not a gateway database: %w", path, err)
	}
	return db, nil
}

// openSearchIndex opens the existing search.db (the gateway's mirror of
// messages in messages_fts) so session cleanup can drop pruned sessions from
// it. Returns nil when search is disabled or the file does not exist.
func openSearchIndex(env *maintenanceEnv) *sql.DB {
	if env.cfg == nil || !env.cfg.Search.IsEnabled() {
		return nil
	}
	path := searchdb.ResolvePath(env.cfg.Search.Path, env.dbPath)
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	db, err := sql.Open("sqlite", database.BuildDSN(path))
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: search index %s: %v (it is rebuilt at gateway startup)\n", path, err)
		return nil
	}
	db.SetMaxOpenConns(1)
	return db
}

func maintenanceLogger() *log.Logger {
	if maintenanceVerbose && !maintenanceJSONOutput {
		return log.New(os.Stdout, "[Maintenance] ", log.LstdFlags)
	}
	if maintenanceVerbose {
		return log.New(os.Stderr, "[Maintenance] ", log.LstdFlags)
	}
	return log.New(io.Discard, "", 0)
}

// runMaintenanceTasks executes every maintenance task: the existing ones
// always, the housekeeping tasks (db_optimize and the others) when due.
func runMaintenanceTasks(cmd *cobra.Command, args []string) error {
	env, err := loadMaintenanceEnv()
	if err != nil {
		return fmt.Errorf("failed to load maintenance configuration: %w", err)
	}
	res, err := runHousekeeping(env, nil)
	if err != nil {
		return fmt.Errorf("failed to run maintenance tasks: %w", err)
	}
	return displayMaintenanceResults(os.Stdout, env, res)
}

// runSpecificMaintenanceTask executes a single maintenance task, due or not.
func runSpecificMaintenanceTask(cmd *cobra.Command, args []string) error {
	env, err := loadMaintenanceEnv()
	if err != nil {
		return fmt.Errorf("failed to load maintenance configuration: %w", err)
	}
	res, err := runHousekeeping(env, []string{args[0]})
	if err != nil {
		return err
	}
	return displayMaintenanceResults(os.Stdout, env, res)
}

// maintenanceNoScheduleNote is shown by `status` (conduit-3kgo): the
// deleting tasks run only when invoked; the gateway runs the
// non-destructive housekeeping tasks itself only when configured to.
const maintenanceNoScheduleNote = "Maintenance runs when invoked ('conduit maintenance run' or 'run-task'); " +
	"apart from the non-destructive housekeeping tasks the gateway runs when maintenance.scheduler.enabled is set, " +
	"there is no background schedule. Use a system timer to run it periodically; 'conduit maintenance report' shows the run history."

// fileSize returns the size of path, or 0.
func fileSize(path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return st.Size()
}

// showMaintenanceStatus shows the database, its sessions per prefix and what
// a run would prune now. Read-only.
func showMaintenanceStatus(cmd *cobra.Command, args []string) error {
	env, err := loadMaintenanceEnv()
	if err != nil {
		return fmt.Errorf("failed to load maintenance configuration: %w", err)
	}
	db, err := initDatabase(env.dbPath)
	if err != nil {
		return err
	}
	defer db.Close()

	rep, err := maintenance.PlanPrune(context.Background(), db, maintenance.RetentionPolicy{
		RetentionDays:    env.mcfg.Sessions.RetentionDays,
		PrunablePrefixes: env.mcfg.Sessions.PrunablePrefixes,
	}, time.Now())
	if err != nil {
		return err
	}
	fts, err := maintenance.PlanFTSRepair(context.Background(), db) // nil without messages_fts
	if err != nil {
		return err
	}
	size, wal := fileSize(env.dbPath), fileSize(env.dbPath+"-wal")

	if maintenanceJSONOutput {
		// backups: existing backups (kept + removed) and what the rotation
		// after the next backup would remove (conduit-16f0).
		backups, berr := maintenance.PlanBackupRotation(env.dbPath, env.mcfg.Sessions.BackupDir, env.mcfg.Sessions.KeepBackups, 1)
		if berr != nil {
			return berr
		}
		return json.NewEncoder(os.Stdout).Encode(map[string]interface{}{
			"backups":    backups,
			"database":   env.dbPath,
			"size_bytes": size,
			"wal_bytes":  wal,
			"message":    maintenanceNoScheduleNote,
			"config":     env.mcfg,
			"session_cleanup": map[string]interface{}{
				"cleanup_enabled": env.mcfg.Sessions.CleanupEnabled,
				"plan":            rep,
			},
			"fts_index": fts,
		})
	}

	out := os.Stdout
	fmt.Fprintf(out, "Database: %s\n", env.dbPath)
	fmt.Fprintf(out, "Size: %.1f MB (+ %.1f MB WAL); vacuum threshold %d MB\n",
		float64(size)/(1<<20), float64(wal)/(1<<20), env.mcfg.Database.VacuumThreshold)
	fmt.Fprintf(out, "Rows: %d sessions, %d messages\n\n", rep.TotalSessions, rep.TotalMessages)

	fmt.Fprintln(out, "Sessions per key prefix:")
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "  PREFIX\tSESSIONS\tEMPTY\tMESSAGES\tLAST ACTIVITY (UTC)")
	for _, c := range rep.Inventory {
		fmt.Fprintf(w, "  %s\t%d\t%d\t%d\t%s\n", c.Prefix, c.Sessions, c.EmptySessions, c.Messages, fmtTime(c.Newest))
	}
	w.Flush()
	fmt.Fprintln(out)
	if !env.mcfg.Sessions.CleanupEnabled {
		fmt.Fprintln(out, "Session cleanup is disabled.")
	}
	printPruneReport(out, rep)
	switch {
	case fts == nil:
		fmt.Fprintln(out, "\nSearch index (messages_fts): not present")
	case fts.InSync():
		fmt.Fprintf(out, "\nSearch index (messages_fts): in sync (%d rows)\n", fts.IndexRows)
	default:
		fmt.Fprintf(out, "\nSearch index (messages_fts): %s\nRepair with 'conduit maintenance run-task fts_rebuild'.\n", fts.Summary())
	}
	printBackupStatus(out, env.dbPath, env.mcfg.Sessions)
	fmt.Fprintf(out, "\nNote: %s\n", maintenanceNoScheduleNote)
	return nil
}

// showMaintenanceConfig displays the current maintenance configuration
func showMaintenanceConfig(cmd *cobra.Command, args []string) error {
	env, err := loadMaintenanceEnv()
	if err != nil {
		return fmt.Errorf("failed to load maintenance configuration: %w", err)
	}
	mc := env.mcfg

	if maintenanceJSONOutput {
		return json.NewEncoder(os.Stdout).Encode(mc)
	}

	fmt.Printf("Maintenance Configuration (%s):\n", env.source)
	fmt.Printf("  Database: %s\n", env.dbPath)

	fmt.Println("\nSession Cleanup:")
	fmt.Printf("  Cleanup Enabled: %t\n", mc.Sessions.CleanupEnabled)
	fmt.Printf("  Retention Days: %d\n", mc.Sessions.RetentionDays)
	fmt.Printf("  Prunable Prefixes: %s\n", strings.Join(mc.Sessions.PrunablePrefixes, ", "))
	fmt.Printf("  Protected (never pruned): %s and any other prefix\n", strings.Join(protectedPrefixes(), ", "))
	fmt.Printf("  Batch Size: %d sessions per transaction\n", mc.Sessions.BatchSize)
	fmt.Printf("  Backup Before Prune: %t\n", mc.Sessions.BackupBeforePrune)
	fmt.Printf("  Backup Dir: %s\n", orDefault(mc.Sessions.BackupDir, "(next to the database)"))
	fmt.Printf("  Keep Backups: %s\n", keepBackupsLabel(mc.Sessions.KeepBackups))

	fmt.Println("\nDatabase Configuration:")
	fmt.Printf("  Vacuum Enabled: %t\n", mc.Database.VacuumEnabled)
	fmt.Printf("  Vacuum Threshold: %d MB\n", mc.Database.VacuumThreshold)
	fmt.Printf("  Backup Before Vacuum: %t\n", mc.Database.BackupBeforeVacuum)
	fmt.Printf("  Optimize Indexes: %t\n", mc.Database.OptimizeIndexes)

	return nil
}

func protectedPrefixes() []string {
	return append([]string(nil), config.ProtectedSessionPrefixes...)
}

func keepBackupsLabel(n int) string {
	if n <= 0 {
		return "all (rotation off)"
	}
	return fmt.Sprintf("newest %d <db>.backup.<timestamp> files", n)
}

// printBackupStatus lists the maintenance backups of the database and what
// the rotation after the next backup would remove (conduit-16f0).
func printBackupStatus(out io.Writer, dbPath string, cfg maintenance.SessionConfig) {
	rot, err := maintenance.PlanBackupRotation(dbPath, cfg.BackupDir, cfg.KeepBackups, 1)
	if err != nil {
		fmt.Fprintf(out, "\nBackups: %v\n", err)
		return
	}
	all := append(append([]maintenance.BackupFile(nil), rot.Kept...), rot.Removed...)
	var total int64
	for _, b := range all {
		total += b.Size
	}
	fmt.Fprintf(out, "\nBackups in %s: %d (%.1f MB); keep %s\n",
		rot.Dir, len(all), float64(total)/(1<<20), keepBackupsLabel(cfg.KeepBackups))
	if len(all) == 0 {
		return
	}
	removed := make(map[string]bool, len(rot.Removed))
	for _, b := range rot.Removed {
		removed[b.Path] = true
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "  BACKUP\tTIME (UTC)\tSIZE\tNEXT BACKUP")
	for _, b := range all {
		next := "keep"
		if removed[b.Path] {
			next = "remove"
		}
		fmt.Fprintf(w, "  %s\t%s\t%.1f MB\t%s\n", filepath.Base(b.Path), fmtTime(b.Time), float64(b.Size)/(1<<20), next)
	}
	w.Flush()
}

// printBackupRotation renders the rotation done (or planned) after a backup.
func printBackupRotation(out io.Writer, rot *maintenance.BackupRotation, dryRun bool) {
	if rot == nil {
		return
	}
	fmt.Fprintf(out, "Backups: %s\n", rot.Summary(dryRun))
	for _, b := range rot.Removed {
		verb := "removed"
		if dryRun {
			verb = "would remove"
		}
		fmt.Fprintf(out, "  %s %s\n", verb, filepath.Base(b.Path))
	}
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format("2006-01-02 15:04:05")
}

// printPruneReport renders a session-cleanup plan or result.
func printPruneReport(out io.Writer, rep *maintenance.PruneReport) {
	fmt.Fprintf(out, "Session retention: %d days (cutoff %s UTC); prunable prefixes: %s\n",
		rep.RetentionDays, fmtTime(rep.Cutoff), strings.Join(rep.PrunablePrefixes, ", "))

	title := "Deleted:"
	if rep.DryRun {
		title = "Would delete:"
	}
	fmt.Fprintln(out, title)
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "  PREFIX\tSESSIONS\tEMPTY\tMESSAGES\tOLDEST ACTIVITY\tNEWEST ACTIVITY")
	for _, c := range rep.Prune {
		fmt.Fprintf(w, "  %s\t%d\t%d\t%d\t%s\t%s\n", c.Prefix, c.Sessions, c.EmptySessions, c.Messages, fmtTime(c.Oldest), fmtTime(c.Newest))
	}
	fmt.Fprintf(w, "  total\t%d\t\t%d\t\t\n", rep.PruneSessions, rep.PruneMessages)
	w.Flush()

	fmt.Fprintf(out, "Kept although older than the cutoff (not prunable): %d sessions, %d messages\n",
		rep.KeptProtectedSessions, rep.KeptProtectedMessages)
	if len(rep.KeptProtected) > 0 {
		w = tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "  PREFIX\tOLD SESSIONS\tOLD MESSAGES")
		for _, c := range rep.KeptProtected {
			fmt.Fprintf(w, "  %s\t%d\t%d\n", c.Prefix, c.Sessions, c.Messages)
		}
		w.Flush()
	}
	fmt.Fprintf(out, "Kept automated sessions: %d within retention, %d with unparseable timestamps\n",
		rep.KeptRecent, rep.KeptUnparseable)

	if rep.DryRun {
		printBackupRotation(out, rep.BackupRotation, true)
		return
	}
	if rep.BackupPath != "" {
		fmt.Fprintf(out, "Backup: %s\n", rep.BackupPath)
	}
	printBackupRotation(out, rep.BackupRotation, false)
	fmt.Fprintf(out, "Result: deleted %d sessions and %d messages in %d batches (%v)",
		rep.SessionsDeleted, rep.MessagesDeleted, rep.Batches, rep.ExecuteDuration.Round(time.Millisecond))
	if rep.SkippedChanged > 0 {
		fmt.Fprintf(out, "; %d skipped (active since planning)", rep.SkippedChanged)
	}
	fmt.Fprintln(out)
	if rep.SummariesDeleted+rep.MappingsDeleted+rep.SearchIndexDeleted > 0 {
		fmt.Fprintf(out, "Also removed: %d session summaries, %d Claude Code session mappings, %d search.db index rows\n",
			rep.SummariesDeleted, rep.MappingsDeleted, rep.SearchIndexDeleted)
	}
	for _, w := range rep.SearchIndexWarnings {
		fmt.Fprintf(out, "Warning: search index: %s (the gateway rebuilds it at startup)\n", w)
	}
}

// displayMaintenanceResults shows the results of the tasks in order and
// decides the exit status (M1): the command fails when a required task
// (the existing four in a `run`, the named task in a `run-task`, every
// task with --strict) failed or was not run. Any other failure is printed
// as a warning and recorded, and the command succeeds.
func displayMaintenanceResults(out io.Writer, env *maintenanceEnv, res *maintenanceOutcome) error {
	var failedRequired, failedOther []string
	for _, name := range res.order {
		if st, ok := res.status[name]; ok && !st.LastResult.Success {
			if res.required[name] {
				failedRequired = append(failedRequired, name)
			} else {
				failedOther = append(failedOther, name)
			}
		}
	}
	var notRunRequired []string
	for _, name := range res.notRun {
		if res.required[name] {
			notRunRequired = append(notRunRequired, name)
		}
	}
	exitErr := func() error {
		var parts []string
		if n := len(failedRequired); n > 0 {
			parts = append(parts, fmt.Sprintf("%d maintenance task(s) failed: %s", n, strings.Join(failedRequired, ", ")))
		}
		if n := len(notRunRequired); n > 0 {
			parts = append(parts, fmt.Sprintf("%d maintenance task(s) not run (%s): %s", n, res.stopped, strings.Join(notRunRequired, ", ")))
		}
		if len(parts) == 0 {
			return nil
		}
		return errors.New(strings.Join(parts, "; "))
	}

	if maintenanceJSONOutput {
		results := make([]map[string]interface{}, 0, len(res.order))
		for _, name := range res.order {
			if st, ok := res.status[name]; ok {
				results = append(results, map[string]interface{}{"task": name, "status": st, "required": res.required[name]})
			}
		}
		if err := json.NewEncoder(out).Encode(map[string]interface{}{
			"database": env.dbPath,
			"dry_run":  maintenanceDryRun,
			"results":  results,
			"not_run":  res.notRun,
			"stopped":  res.stopped,
		}); err != nil {
			return err
		}
		return exitErr()
	}

	fmt.Fprintf(out, "Database: %s\n", env.dbPath)
	if maintenanceDryRun {
		fmt.Fprintln(out, "DRY RUN: nothing is changed.")
	}
	for _, name := range res.order {
		st, ok := res.status[name]
		if !ok {
			continue
		}
		r := st.LastResult
		state := "SUCCESS"
		if !r.Success {
			state = "FAILED"
		}
		fmt.Fprintf(out, "\n== %s: %s (%v)\n%s\n", name, state, r.Duration.Round(time.Millisecond), r.Message)
		if r.SpaceReclaimed > 0 {
			fmt.Fprintf(out, "Space reclaimed: %.1f MB\n", float64(r.SpaceReclaimed)/(1<<20))
		}
		if rep, ok := r.Details.(*maintenance.PruneReport); ok {
			printPruneReport(out, rep)
		}
		if rep, ok := r.Details.(*ThreadRetentionReport); ok {
			printThreadRetention(out, rep)
		}
		if outs, ok := r.Details.([]housekeeping.DBOutcome); ok {
			printDBOutcomes(out, outs)
		}
		if r.Error != nil {
			fmt.Fprintf(out, "Error: %v\n", r.Error)
		}
	}
	if len(res.notRun) > 0 {
		fmt.Fprintf(out, "\nNot run (%s): %s\n", res.stopped, strings.Join(res.notRun, ", "))
	}
	for _, name := range failedOther {
		fmt.Fprintf(out, "Warning: housekeeping task %s failed (recorded; see 'conduit maintenance report'; --strict makes this fail the run)\n", name)
	}
	for _, w := range res.warnings {
		fmt.Fprintf(out, "Warning: %s\n", w)
	}
	return exitErr()
}

// threadDeletionMode is the configured threads.deletion mode.
func threadDeletionMode(cfg *config.Config) string {
	if cfg == nil {
		return threads.DeletionOff
	}
	return cfg.Threads.EffectiveDeletion()
}

// searchExpected reports whether a search index file exists: then a purge
// with no open index fails (and is retried). With search enabled and no
// file, the gateway rebuilds the index from gateway.db, where the deleted
// session no longer is.
func searchExpected(env *maintenanceEnv) bool {
	if env.cfg == nil {
		return false
	}
	_, err := os.Stat(searchdb.ResolvePath(env.cfg.Search.Path, env.dbPath))
	return err == nil
}

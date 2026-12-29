package maintenance

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"conduit/internal/camera/detections"
	"conduit/internal/config"
	"conduit/internal/datadir"
	"conduit/internal/housekeeping"
	"conduit/internal/memberindex"
	"conduit/internal/searchdb"
)

// Housekeeping glue shared by the gateway (in-process scheduler,
// GET /api/housekeeping) and the CLI (`conduit maintenance run`, `report`):
// where every database and file family lives, given a config, and how the
// registry, runner and report are put together. internal/housekeeping
// itself knows nothing about the config.

// HousekeepingEnv is what the glue needs.
type HousekeepingEnv struct {
	// Cfg may be nil (CLI with --database and no config file): then only
	// the gateway database and the files derived from its path are known.
	Cfg    *config.Config
	DBPath string
	// DB is the open gateway.db, borrowed (never closed here).
	DB *sql.DB
	// BackupDir is maintenance.backup_dir ("" = next to the database).
	BackupDir string
	// ConfigPath is the loaded config file; backup_create archives from
	// it ("" = backup_create fails when it would run).
	ConfigPath string
	// Logf, when set, is told about degraded setups (the lease falling
	// back to the shared pool).
	Logf func(format string, args ...any)
	// NoPhaseA leaves the housekeeping tasks out of the registry
	// (maintenance.housekeeping.cli_tasks false): the CLI then runs only
	// the existing tasks and opens no other database.
	NoPhaseA bool
	// SessionBusy, when set, reports a session with a turn in progress
	// (the gateway's state tracker): session_retention_human never
	// deletes one.
	SessionBusy func(key string) bool
	// GatewayRunning, when set (the CLI), reports a live gateway:
	// session_retention_human then records a dry run instead of deleting.
	GatewayRunning func() bool
}

// legacyInfo describes the existing `conduit maintenance` tasks for the
// registry (housekeeping.LegacyTaskNames, in their run order).
var legacyInfo = map[string]struct {
	desc        string
	destructive bool
	touches     []string
}{
	"session_cleanup": {"Delete automated sessions (cron_, heartbeat_, subagent_, test_) and their messages past retention", true,
		[]string{"gateway.db automated sessions", "search.db rows of those sessions", "maintenance backups (rotation)"}},
	"thread_retention":     {"Report archived threads past their retention (kept until a summary exists)", false, []string{"nothing (report only)"}},
	"fts_rebuild":          {"Repair the messages_fts search index: delete stale rows, index missing messages", false, []string{"gateway.db messages_fts"}},
	"database_maintenance": {"VACUUM gateway.db above the threshold (backup first) and ANALYZE", false, []string{"gateway.db (VACUUM, ANALYZE)", "maintenance backups (rotation)"}},
}

// Generation caps of the rotated audit files the report checks (kept
// here, not imported: the SSH tool is build-tagged and the members
// package's cap is unexported). Each must match its writer:
// policy.DecisionLogGenerations, members auditGenerations, ssh
// AuditGenerations.
const (
	policyDecisionGenerations = 5
	memberAuditGenerations    = 5
	sshAuditGenerations       = 5
)

// LegacyTaskTimeout bounds each existing task as the one 30-minute context
// of `conduit maintenance run` always did.
const LegacyTaskTimeout = 30 * time.Minute

// LegacySpec is the registry spec of an existing task.
func LegacySpec(name, description string, destructive bool) housekeeping.Spec {
	info := legacyInfo[name]
	if description == "" {
		description = info.desc
	}
	return housekeeping.Spec{
		Name: name, Description: description, Touches: info.touches,
		Destructive: destructive, DryRun: true, Policy: housekeeping.PolicyOn,
		Legacy: true, Timeout: LegacyTaskTimeout,
	}
}

// LegacyStubs are the existing tasks as the gateway registers them: for the
// report only (their last runs, from the history). They never run in the
// gateway: the scheduler skips Legacy tasks, and running one by name here
// fails.
func LegacyStubs() []housekeeping.Task {
	var out []housekeeping.Task
	for _, name := range housekeeping.LegacyTaskNames {
		info := legacyInfo[name]
		out = append(out, &housekeeping.FuncTask{
			S: LegacySpec(name, info.desc, info.destructive),
			F: func(context.Context, bool) housekeeping.Result {
				return housekeeping.Result{OK: false, Summary: "runs only from `conduit maintenance run`"}
			},
		})
	}
	return out
}

// OpenCareDB opens an existing database for housekeeping (one connection,
// housekeeping.CareDSN: never creates, never changes the journal mode).
func OpenCareDB(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", housekeeping.CareDSN(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// dataRoot returns the data directory, or "" when no config names one.
func (e HousekeepingEnv) dataRoot() string {
	if e.Cfg == nil {
		return ""
	}
	dd, err := datadir.New(e.Cfg.DataDir)
	if err != nil {
		return ""
	}
	return dd.Root()
}

func (e HousekeepingEnv) workspace() string {
	if e.Cfg == nil {
		return ""
	}
	return e.Cfg.Workspace.ContextDir
}

// memberDirRe matches a member directory name (m_<slug> ids and the
// registry's own names); "shared" is the household space, not a member.
var memberDirRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// Targets lists the databases: gateway, search, brain and vector (paths
// from the config or derived from the gateway database), and with a data
// directory every member's brain.db and the household shared.db. Missing
// files are listed too; the tasks skip them and never create them.
func (e HousekeepingEnv) Targets() []housekeeping.DBTarget {
	out := []housekeeping.DBTarget{{Name: "gateway", Kind: housekeeping.KindGateway, Path: e.DBPath, DB: e.DB}}
	searchPath, brainPath, vectorPath := "", config.DeriveBrainDBPath(e.DBPath), config.DeriveVectorDBPath(e.DBPath)
	if e.Cfg != nil {
		searchPath = e.Cfg.Search.Path
		if e.Cfg.Brain.Path != "" {
			brainPath = e.Cfg.Brain.Path
		}
		if e.Cfg.Vector.Path != "" {
			vectorPath = e.Cfg.Vector.Path
		}
	}
	out = append(out,
		housekeeping.DBTarget{Name: "search", Kind: housekeeping.KindSearch, Path: searchdb.ResolvePath(searchPath, e.DBPath)},
		housekeeping.DBTarget{Name: "brain", Kind: housekeeping.KindBrain, Path: brainPath},
		housekeeping.DBTarget{Name: "vector", Kind: housekeeping.KindVector, Path: vectorPath},
	)
	root := e.dataRoot()
	if root == "" {
		return out
	}
	membersDir := filepath.Join(root, "members")
	entries, _ := os.ReadDir(membersDir)
	var ids []string
	for _, ent := range entries {
		if ent.IsDir() && ent.Name() != "shared" && memberDirRe.MatchString(ent.Name()) {
			ids = append(ids, ent.Name())
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		p := filepath.Join(membersDir, id, "brain.db")
		if _, err := os.Lstat(p); err != nil {
			continue
		}
		out = append(out, housekeeping.DBTarget{Name: "member_brain:" + id, Kind: housekeeping.KindMemberBrain, Path: p, Member: id})
	}
	out = append(out, housekeeping.DBTarget{Name: "shared", Kind: housekeeping.KindShared, Path: filepath.Join(membersDir, "shared", "shared.db")})
	return out
}

var dailyMemoryRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}.*\.md$`)

// notDatabaseFile leaves SQLite files out of a family (they are measured
// as databases).
func notDatabaseFile(base string) bool {
	return !strings.HasSuffix(base, ".db") && !strings.HasSuffix(base, ".db-wal") && !strings.HasSuffix(base, ".db-shm")
}

// Families lists the file families the report measures.
func (e HousekeepingEnv) Families() []housekeeping.FamilySpec {
	var out []housekeeping.FamilySpec
	if root := e.dataRoot(); root != "" {
		out = append(out,
			housekeeping.FamilySpec{Name: "logs", Path: filepath.Join(root, "logs")},
			housekeeping.FamilySpec{Name: "media", Path: filepath.Join(root, "media")},
			housekeeping.FamilySpec{Name: "camera_stills", Path: filepath.Join(root, detections.DirName)},
			housekeeping.FamilySpec{Name: "surface", Path: filepath.Join(root, "surface")},
			housekeeping.FamilySpec{Name: "members_files", Path: filepath.Join(root, "members"), Match: notDatabaseFile},
			housekeeping.FamilySpec{Name: "members_search_index", Path: filepath.Join(root, "members"), Match: memberindex.IsFile},
		)
	}
	if ws := e.workspace(); ws != "" {
		mem := filepath.Join(ws, "memory")
		out = append(out,
			housekeeping.FamilySpec{Name: "uploads", Path: filepath.Join(ws, "uploads")},
			housekeeping.FamilySpec{Name: "daily_memory", Path: mem, Match: dailyMemoryRe.MatchString},
			housekeeping.FamilySpec{Name: "cron_failure_log", Path: filepath.Join(mem, "cron-log.jsonl"), Rotations: true},
			housekeeping.FamilySpec{Name: "recall_events", Path: filepath.Join(mem, config.RecallEventsFile), Rotations: true},
		)
	}
	if e.DBPath != "" {
		base := filepath.Base(e.DBPath) + ".backup."
		out = append(out, housekeeping.FamilySpec{
			Name: "maintenance_backups", Path: backupDir(e.DBPath, e.BackupDir),
			Match: func(b string) bool { return strings.HasPrefix(b, base) },
		})
	}
	return out
}

// Collector returns the inventory collector for e.
func (e HousekeepingEnv) Collector() *housekeeping.Collector {
	return &housekeeping.Collector{Targets: e.Targets, Open: OpenCareDB, Families: e.Families}
}

// NewHousekeepingRunner builds the registry (pre first, in order, then the
// Phase A tasks unless e.NoPhaseA) and a runner over gateway.db's history
// and lease. With record false (dry runs, reports) the runner has no lease
// and records nothing, and the history is read only if its table already
// exists. With record true the lease gets its own connection to gateway.db
// (housekeeping.LeaseDSN: one-second busy timeout), so a renewal never
// queues behind this process's own long write; close it with the returned
// func.
func NewHousekeepingRunner(ctx context.Context, e HousekeepingEnv, holder string, record bool, pre ...housekeeping.Task) (*housekeeping.Runner, func(), error) {
	closeFn := func() {}
	reg := housekeeping.NewRegistry()
	for _, t := range pre {
		if err := reg.Register(t); err != nil {
			return nil, closeFn, err
		}
	}
	if !e.NoPhaseA {
		care := &housekeeping.DBCare{Targets: e.Targets, Open: OpenCareDB}
		if err := housekeeping.RegisterPhaseA(reg, care, e.Collector()); err != nil {
			return nil, closeFn, err
		}
		if err := reg.Register(&housekeeping.BrainExpiredPurgeTask{Care: care}); err != nil {
			return nil, closeFn, err
		}
		tasks := e.backupTasks().Tasks()
		if e.DB != nil {
			cfg := e.Cfg
			tasks = append(tasks, (&AuthPrune{DB: e.DB, AuditKey: func() []byte { return AuditKeyFor(cfg) }}).Tasks()...)
		}
		tasks = append(tasks, e.RetentionTasks(care)...)
		for _, t := range tasks {
			if err := reg.Register(t); err != nil {
				return nil, closeFn, err
			}
		}
	}
	r := &housekeeping.Runner{Registry: reg, Holder: holder}
	if root := e.dataRoot(); root != "" && record {
		r.Audit = housekeeping.NewDeletionLog(filepath.Join(root, "logs"))
	}
	if e.Cfg != nil {
		s := e.Cfg.Maintenance.Scheduler
		r.Overrides = s.Overrides()
		r.TaskTimeout, r.Budget = s.TaskTimeout.Duration(), s.RunBudget.Duration()
	}
	switch {
	case e.DB == nil:
	case record:
		if err := housekeeping.EnsureSchema(ctx, e.DB); err != nil {
			return nil, closeFn, err
		}
		r.History = housekeeping.NewSQLHistory(e.DB)
		leaseDB := e.DB
		ldb, err := openLeaseDB(ctx, e.DBPath)
		if err == nil {
			leaseDB, closeFn = ldb, func() { ldb.Close() }
		} else if e.Logf != nil {
			e.Logf("housekeeping: lease connection to %s not opened (%v); the lease uses the shared pool, so a renewal can queue behind this process's own long writes", e.DBPath, err)
		}
		r.Lease = housekeeping.NewSQLLease(leaseDB, housekeeping.LeaseName)
	case housekeeping.HasSchema(ctx, e.DB):
		r.History = housekeeping.NewSQLHistory(e.DB)
	}
	return r, closeFn, nil
}

// backupTasks returns the scheduled backup tasks for e (policy off when
// maintenance.backups.dir is not set, or without a config).
func (e HousekeepingEnv) backupTasks() *BackupTasks {
	bt := &BackupTasks{ConfigPath: e.ConfigPath}
	if e.Cfg != nil {
		bt.Cfg = e.Cfg.Maintenance.Backups
	}
	return bt
}

// openLeaseDB opens the lease's own connection (housekeeping.LeaseDSN).
func openLeaseDB(ctx context.Context, path string) (*sql.DB, error) {
	if path == "" {
		return nil, errors.New("no database path")
	}
	db, err := sql.Open("sqlite", housekeeping.LeaseDSN(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// SchedulerWindow returns the in-process scheduler's window: the configured
// one, else the agent heartbeat's quiet hours when enabled, else
// housekeeping.DefaultWindow; all on the config's timezone.
func SchedulerWindow(cfg *config.Config) (housekeeping.Window, error) {
	if cfg == nil {
		return housekeeping.ParseWindow(housekeeping.DefaultWindow, nil)
	}
	if w := cfg.Maintenance.Scheduler.Window; w != "" {
		return housekeeping.ParseWindow(w, cfg.GetLocation())
	}
	if cfg.AgentHeartbeat.QuietEnabled {
		return housekeeping.Window{Inside: cfg.AgentHeartbeat.IsQuietTime}, nil
	}
	return housekeeping.ParseWindow(housekeeping.DefaultWindow, cfg.GetLocation())
}

// ReportInput is what BuildHousekeepingReport needs beyond the env.
type ReportInput struct {
	Runner    *housekeeping.Runner
	Scheduler housekeeping.SchedulerInfo
	// Inventory, when set, is used instead of measuring now.
	Inventory *housekeeping.Inventory
}

// BuildHousekeepingReport measures (unless given an inventory), reads the
// history and judges warnings. It never writes.
func BuildHousekeepingReport(ctx context.Context, e HousekeepingEnv, in ReportInput) *housekeeping.Report {
	inv := in.Inventory
	if inv == nil {
		inv = e.Collector().Collect(ctx)
	}
	var (
		prev   *housekeeping.Inventory
		states map[string]housekeeping.TaskState
	)
	if in.Runner != nil {
		states, _ = in.Runner.States(ctx)
		if in.Runner.History != nil {
			if last, err := in.Runner.History.Latest(ctx, "inventory"); err == nil && last != nil {
				prev, _ = housekeeping.DecodeInventory(last)
			}
		}
	}
	if prev != nil && !prev.Taken.Before(inv.Taken) {
		prev = nil // not older than this one: no growth to show
	}
	if in.Scheduler.Lease == nil && e.DB != nil && housekeeping.HasSchema(ctx, e.DB) {
		in.Scheduler.Lease, _ = housekeeping.NewSQLLease(e.DB, housekeeping.LeaseName).Current(ctx, inv.Taken)
	}
	var backups *housekeeping.Backups
	if list, err := ListBackups(e.DBPath, e.BackupDir); err == nil {
		backups = &housekeeping.Backups{Dir: backupDir(e.DBPath, e.BackupDir), Count: len(list)}
		for i, b := range list {
			backups.Bytes += b.Size
			if i == 0 {
				t := b.Time
				backups.Newest = &t
			}
		}
	}
	diskPath := e.dataRoot()
	if diskPath == "" {
		diskPath = filepath.Dir(e.DBPath)
	}
	th := housekeeping.DefaultThresholds()
	if e.Cfg != nil {
		th = e.Cfg.Maintenance.Warnings.Thresholds()
	}
	var archives *housekeeping.ArchiveInfo
	if e.Cfg != nil && e.Cfg.Maintenance.Backups.Enabled() {
		b := e.Cfg.Maintenance.Backups
		every := b.EffectiveEvery()
		if o, ok := e.Cfg.Maintenance.Scheduler.Tasks["backup_create"]; ok && o.Every > 0 {
			every = o.Every.Duration()
		}
		archives = housekeeping.InspectArchives(b.Dir, every, inv.Taken)
		archives.MaxTotalBytes = b.RotationPolicy().MaxTotalBytes
	}
	var audit []housekeeping.AuditFileInfo
	if root := e.dataRoot(); root != "" {
		logs := filepath.Join(root, "logs")
		specs := []housekeeping.AuditFileSpec{
			{Name: "policy-decisions", Path: filepath.Join(logs, "policy-decisions.jsonl"), Generations: policyDecisionGenerations},
			{Name: "principals", Path: filepath.Join(logs, "principals.jsonl"), Generations: memberAuditGenerations},
			{Name: "housekeeping", Path: filepath.Join(logs, housekeeping.DeletionLogFile), Generations: housekeeping.DeletionLogGenerations},
		}
		if e.Cfg != nil && e.Cfg.RemoteSSH.Audit.Enabled {
			specs = append(specs, housekeeping.AuditFileSpec{Name: "ssh-audit", Path: e.Cfg.RemoteSSH.Audit.LogPath, Generations: sshAuditGenerations})
		}
		audit = housekeeping.InspectAuditFiles(specs, inv.Taken)
	}
	return housekeeping.Build(housekeeping.BuildInput{
		Now: inv.Taken, Inventory: inv, Previous: prev, Runner: in.Runner, States: states,
		Thresholds: th, Disk: housekeeping.DiskOf(diskPath), Backups: backups, Archives: archives, Audit: audit, Scheduler: in.Scheduler,
		Retention: RetentionPlans(ctx, in.Runner, e.DB),
	})
}

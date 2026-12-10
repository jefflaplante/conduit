package maintenance

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"conduit/internal/config"
	"conduit/internal/datadir"
	"conduit/internal/housekeeping"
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
			housekeeping.FamilySpec{Name: "surface", Path: filepath.Join(root, "surface")},
			housekeeping.FamilySpec{Name: "members_files", Path: filepath.Join(root, "members"), Match: notDatabaseFile},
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
// Phase A tasks) and a runner over gateway.db's history and lease. With
// record false (dry runs, reports) the runner has no lease and records
// nothing, and the history is read only if its table already exists.
func NewHousekeepingRunner(ctx context.Context, e HousekeepingEnv, holder string, record bool, pre ...housekeeping.Task) (*housekeeping.Runner, error) {
	reg := housekeeping.NewRegistry()
	for _, t := range pre {
		if err := reg.Register(t); err != nil {
			return nil, err
		}
	}
	care := &housekeeping.DBCare{Targets: e.Targets, Open: OpenCareDB}
	if err := housekeeping.RegisterPhaseA(reg, care, e.Collector()); err != nil {
		return nil, err
	}
	r := &housekeeping.Runner{Registry: reg, Holder: holder}
	if e.Cfg != nil {
		s := e.Cfg.Maintenance.Scheduler
		r.Overrides = s.Overrides()
		r.TaskTimeout, r.Budget = s.TaskTimeout.Duration(), s.RunBudget.Duration()
	}
	switch {
	case e.DB == nil:
	case record:
		if err := housekeeping.EnsureSchema(ctx, e.DB); err != nil {
			return nil, err
		}
		r.History = housekeeping.NewSQLHistory(e.DB)
		r.Lease = housekeeping.NewSQLLease(e.DB, housekeeping.LeaseName)
	case housekeeping.HasSchema(ctx, e.DB):
		r.History = housekeeping.NewSQLHistory(e.DB)
	}
	return r, nil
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
	return housekeeping.Build(housekeeping.BuildInput{
		Now: inv.Taken, Inventory: inv, Previous: prev, Runner: in.Runner, States: states,
		Thresholds: th, Disk: housekeeping.DiskOf(diskPath), Backups: backups, Scheduler: in.Scheduler,
	})
}

package maintenance

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/config"
	"conduit/internal/database"
	"conduit/internal/housekeeping"
)

// hkFixture is a data directory with a gateway.db, a brain.db, two member
// brains, a household shared.db and a few files.
type hkFixture struct {
	cfg  *config.Config
	db   *sql.DB
	path string
	root string
}

func newHKFixture(t *testing.T) hkFixture {
	t.Helper()
	root := t.TempDir()
	t.Setenv(dataDirEnv, root)
	f := hkFixture{root: root, path: filepath.Join(root, "data", "gateway.db")}
	if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", database.BuildDSN(f.path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := database.ConfigureDatabase(db); err != nil {
		t.Fatal(err)
	}
	f.db = db
	mkdb := func(p string) {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		d, err := sql.Open("sqlite", database.BuildDSN(p))
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		if _, err := d.Exec(`CREATE TABLE IF NOT EXISTS t (x TEXT)`); err != nil {
			t.Fatal(err)
		}
	}
	mkdb(config.DeriveBrainDBPath(f.path))
	mkdb(filepath.Join(root, "members", "m_alpha", "brain.db"))
	mkdb(filepath.Join(root, "members", "m_beta", "brain.db"))
	mkdb(filepath.Join(root, "members", "shared", "shared.db"))
	ws := filepath.Join(root, "workspace")
	for p, body := range map[string]string{
		filepath.Join(root, "members", "m_alpha", "notes", "list.md"): "synthetic",
		filepath.Join(root, "logs", "llm-calls.jsonl"):                "{}\n",
		filepath.Join(ws, "memory", "2026-01-01.md"):                  "day",
		filepath.Join(ws, "memory", "notes.md"):                       "not daily",
		filepath.Join(ws, "memory", "cron-log.jsonl"):                 "{}\n",
		filepath.Join(ws, "uploads", "2026-01-01", "abc.png"):         "png",
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Default()
	cfg.Database.Path = f.path
	cfg.Workspace.ContextDir = ws
	f.cfg = cfg
	return f
}

const dataDirEnv = "CONDUIT_DATA_DIR"

func (f hkFixture) env() HousekeepingEnv {
	return HousekeepingEnv{Cfg: f.cfg, DBPath: f.path, DB: f.db}
}

func TestHousekeepingEnv_TargetsAndFamilies(t *testing.T) {
	f := newHKFixture(t)
	var names []string
	for _, tg := range f.env().Targets() {
		names = append(names, tg.Name)
		if tg.Kind == housekeeping.KindMemberBrain && tg.Member == "" {
			t.Errorf("member target without member id: %+v", tg)
		}
	}
	want := "gateway,search,brain,vector,member_brain:m_alpha,member_brain:m_beta,shared"
	if got := strings.Join(names, ","); got != want {
		t.Fatalf("targets = %s, want %s", got, want)
	}
	inv := f.env().Collector().Collect(context.Background())
	byName := map[string]housekeeping.FileFamily{}
	for _, ff := range inv.Files {
		byName[ff.Name] = ff
	}
	if ff := byName["members_files"]; ff.Files != 1 {
		t.Errorf("members_files counts databases or misses notes: %+v", ff)
	}
	if ff := byName["daily_memory"]; ff.Files != 1 {
		t.Errorf("daily_memory = %+v", ff)
	}
	for _, n := range []string{"logs", "uploads", "cron_failure_log"} {
		if byName[n].Files != 1 {
			t.Errorf("%s = %+v", n, byName[n])
		}
	}
	present := 0
	for _, d := range inv.Databases {
		if d.Present {
			present++
		}
		if d.Error != "" {
			t.Errorf("%s: %s", d.Name, d.Error)
		}
	}
	if present != 5 { // gateway, brain, two members, shared (search and vector absent)
		t.Errorf("present databases = %d: %+v", present, inv.Databases)
	}
	for _, p := range []string{filepath.Join(filepath.Dir(f.path), "gateway.search.db"), config.DeriveVectorDBPath(f.path)} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s was created", p)
		}
	}
}

func TestHousekeepingRunner_RecordsAndReports(t *testing.T) {
	f := newHKFixture(t)
	ctx := context.Background()

	// A dry-run/report runner writes nothing, not even the tables.
	dry, err := NewHousekeepingRunner(ctx, f.env(), "cli:test:1", false)
	if err != nil {
		t.Fatal(err)
	}
	if rep, err := dry.Run(ctx, housekeeping.Request{Trigger: housekeeping.TriggerCLI, DryRun: true}); err != nil || len(rep.Runs) != 4 {
		t.Fatalf("dry run = %+v, %v", rep, err)
	}
	if housekeeping.HasSchema(ctx, f.db) {
		t.Fatal("a dry run created the housekeeping tables")
	}

	r, err := NewHousekeepingRunner(ctx, f.env(), "cli:test:1", true)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := r.Run(ctx, housekeeping.Request{Trigger: housekeeping.TriggerCLI})
	if err != nil || rep.Failed() != 0 || len(rep.Runs) != 4 {
		t.Fatalf("run = %+v, %v", rep, err)
	}
	report := BuildHousekeepingReport(ctx, f.env(), ReportInput{Runner: r})
	if len(report.Tasks) != 4 || report.Tasks[0].LastRun == nil || report.Summary.TotalBytes == 0 || report.PreviousAt == nil {
		t.Fatalf("report = %+v", report)
	}
	for _, w := range report.Warnings {
		if w.Code == "task_failed" || w.Code == "db_unreadable" {
			t.Errorf("warning %+v", w)
		}
	}
}

func TestSchedulerWindow(t *testing.T) {
	cfg := config.Default()
	w, err := SchedulerWindow(cfg)
	if err != nil || (w.String() != housekeeping.DefaultWindow && w.String() != "quiet hours") {
		t.Fatalf("default window = %s, %v", w, err)
	}
	cfg.Maintenance.Scheduler.Window = "01:00-02:00"
	if w, err := SchedulerWindow(cfg); err != nil || w.String() != "01:00-02:00" {
		t.Fatalf("configured window = %s, %v", w, err)
	}
	cfg.Maintenance.Scheduler.Window = ""
	cfg.AgentHeartbeat.QuietEnabled = true
	if w, _ := SchedulerWindow(cfg); w.String() != "quiet hours" {
		t.Fatalf("quiet-hours window = %s", w)
	}
}

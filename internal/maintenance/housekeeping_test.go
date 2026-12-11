package maintenance

import (
	"context"
	"database/sql"
	"encoding/json"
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
	dry, closeDry, err := NewHousekeepingRunner(ctx, f.env(), "cli:test:1", false)
	defer closeDry()
	if err != nil {
		t.Fatal(err)
	}
	if rep, err := dry.Run(ctx, housekeeping.Request{Trigger: housekeeping.TriggerCLI, DryRun: true}); err != nil || len(rep.Runs) != 10 {
		t.Fatalf("dry run = %+v, %v", rep, err)
	}
	var n int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM housekeeping_runs`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a dry run recorded %d runs (%v)", n, err)
	}

	r, closeR, err := NewHousekeepingRunner(ctx, f.env(), "cli:test:1", true, LegacyStubs()...)
	defer closeR()
	if err != nil {
		t.Fatal(err)
	}
	// The scheduler's kind of run: the legacy stubs are never run.
	rep, err := r.Run(ctx, housekeeping.Request{Trigger: housekeeping.TriggerScheduler})
	// Phase A (4), brain_expired_purge, tokens/pairings prune and the
	// three report-first retention tasks (session_retention_human is off).
	if err != nil || rep.Failed() != 0 || len(rep.Runs) != 10 {
		t.Fatalf("run = %+v, %v", rep, err)
	}
	report := BuildHousekeepingReport(ctx, f.env(), ReportInput{Runner: r})
	if len(report.Tasks) != 17 || report.Tasks[4].LastRun == nil || report.Summary.TotalBytes == 0 || report.PreviousAt == nil {
		t.Fatalf("report = %+v", report)
	}
	// The existing tasks are listed (from the history) and, never having
	// run, warned about.
	if !report.Tasks[0].Spec.Legacy || report.Tasks[0].Spec.Name != "session_cleanup" {
		t.Fatalf("legacy tasks missing: %+v", report.Tasks[0].Spec)
	}
	var notRunning bool
	for _, w := range report.Warnings {
		if w.Code == "task_failed" || w.Code == "db_unreadable" {
			t.Errorf("warning %+v", w)
		}
		notRunning = notRunning || w.Code == "maintenance_not_running"
	}
	if !notRunning {
		t.Error("no warning that nightly maintenance has not run")
	}
	// The member's id never reaches the recorded inventory.
	var details string
	if err := f.db.QueryRow(`SELECT details FROM housekeeping_runs WHERE task = 'inventory'`).Scan(&details); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(details, "m_alpha") {
		t.Fatalf("recorded inventory names a member: %s", details)
	}
}

func TestHousekeepingRunner_NoPhaseA(t *testing.T) {
	f := newHKFixture(t)
	env := f.env()
	env.NoPhaseA = true
	r, closeR, err := NewHousekeepingRunner(context.Background(), env, "cli:test:1", true, LegacyStubs()...)
	defer closeR()
	if err != nil {
		t.Fatal(err)
	}
	if names := strings.Join(r.Registry.Names(), ","); names != strings.Join(housekeeping.LegacyTaskNames, ",") {
		t.Fatalf("tasks = %s", names)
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

// Item 1: no member id reaches housekeeping_runs, the report or its JSON,
// whichever task ran and whether a member's database worked or not.
func TestHousekeeping_MemberIDsNeverRecorded(t *testing.T) {
	f := newHKFixture(t)
	ctx := context.Background()
	// m_beta's database is damaged: its errors must not name it either.
	if err := os.WriteFile(filepath.Join(f.root, "members", "m_beta", "brain.db"), []byte(strings.Repeat("garbage ", 600)), 0o600); err != nil {
		t.Fatal(err)
	}
	r, closeR, err := NewHousekeepingRunner(ctx, f.env(), "cli:test:1", true, LegacyStubs()...)
	defer closeR()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range housekeeping.PhaseATaskNames {
		if _, err := r.Run(ctx, housekeeping.Request{Trigger: housekeeping.TriggerCLI, Tasks: []string{name}}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := f.db.Query(`SELECT task, summary, COALESCE(details, '') FROM housekeeping_runs`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var task, summary, details string
		if err := rows.Scan(&task, &summary, &details); err != nil {
			t.Fatal(err)
		}
		seen++
		for _, id := range []string{"m_alpha", "m_beta"} {
			if strings.Contains(summary, id) || strings.Contains(details, id) {
				t.Errorf("%s row names %s: %s %s", task, id, summary, details)
			}
		}
	}
	if seen != 4 {
		t.Fatalf("recorded %d runs, want 4", seen)
	}
	rep := BuildHousekeepingReport(ctx, f.env(), ReportInput{Runner: r})
	b, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"m_alpha", "m_beta"} {
		if strings.Contains(string(b), id) {
			t.Fatalf("report names %s: %s", id, b)
		}
	}
	if !strings.Contains(string(b), housekeeping.MemberBrainsName) {
		t.Fatalf("report lacks the folded member entry: %s", b)
	}
}

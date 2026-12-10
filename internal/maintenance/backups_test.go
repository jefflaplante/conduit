package maintenance

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/database"
	"conduit/internal/housekeeping"
)

// backupFixture is a synthetic install with a config file that names a
// backups directory.
type backupFixture struct {
	root, cfgPath, dir, ws string
	cfg                    *config.Config
}

func newBackupFixture(t *testing.T) backupFixture {
	t.Helper()
	root := t.TempDir()
	t.Setenv(dataDirEnv, filepath.Join(root, "data"))
	f := backupFixture{root: root, cfgPath: filepath.Join(root, "config.json"), dir: filepath.Join(root, "backups"), ws: filepath.Join(root, "workspace")}
	for _, d := range []string{filepath.Join(root, "data"), f.ws} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(f.ws, "SOUL.md"), []byte("# Soul (synthetic)"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "data", "auth.json"), []byte(`{"synthetic":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(root, "gateway.db")
	db, err := sql.Open("sqlite", database.BuildDSN(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	if err := database.ConfigureDatabase(db); err != nil {
		t.Fatal(err)
	}
	db.Close()
	cfg := config.Default()
	cfg.Database.Path = dbPath
	cfg.Workspace.ContextDir = f.ws
	cfg.Maintenance.Backups.Dir = f.dir
	if err := cfg.Save(f.cfgPath); err != nil {
		t.Fatal(err)
	}
	f.cfg = cfg
	return f
}

func (f backupFixture) tasks(now time.Time) (create, rotate housekeeping.Task) {
	bt := &BackupTasks{ConfigPath: f.cfgPath, Cfg: f.cfg.Maintenance.Backups, Workspace: f.ws, Now: func() time.Time { return now }}
	ts := bt.Tasks()
	return ts[0], ts[1]
}

func TestBackupTasks_OffWithoutDir(t *testing.T) {
	bt := &BackupTasks{}
	for _, task := range bt.Tasks() {
		s := task.Spec()
		if s.Policy != housekeeping.PolicyOff || s.Host != housekeeping.HostCLI {
			t.Fatalf("%s: policy %s host %s", s.Name, s.Policy, s.Host)
		}
		if res := task.Run(context.Background(), false); res.OK || !strings.Contains(res.Summary, "not set") {
			t.Fatalf("%s ran without a dir: %+v", s.Name, res)
		}
	}
	if err := housekeeping.NewRegistry().Register(bt.Tasks()[1]); err != nil {
		t.Fatalf("rotate spec invalid: %v", err)
	}
	bt.Cfg.Dir = "/srv/backups"
	if p := bt.Tasks()[1].Spec().Policy; p != housekeeping.PolicyReport {
		t.Fatalf("rotate default policy = %s", p)
	}
}

func TestBackupCreate_WritesAndVerifies(t *testing.T) {
	f := newBackupFixture(t)
	now := time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC)
	create, _ := f.tasks(now)
	ctx := context.Background()

	if res := create.Run(ctx, true); !res.OK || !strings.Contains(res.Summary, "would write") {
		t.Fatalf("dry run = %+v", res)
	}
	if _, err := os.Stat(f.dir); !os.IsNotExist(err) {
		t.Fatal("dry run created the directory")
	}
	res := create.Run(ctx, false)
	if !res.OK {
		t.Fatalf("create = %+v", res)
	}
	archive := filepath.Join(f.dir, housekeeping.ArchiveName(now))
	for p, want := range map[string]os.FileMode{f.dir: 0o700, archive: 0o600, archive + housekeeping.VerifiedSuffix: 0o600} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != want {
			t.Errorf("%s mode %v, want %v", p, st.Mode().Perm(), want)
		}
	}
	if err := housekeeping.CheckVerified(archive); err != nil {
		t.Fatal(err)
	}
	list, err := housekeeping.ListArchives(f.dir)
	if err != nil || len(list) != 1 || !list[0].Verified {
		t.Fatalf("list = %+v, %v", list, err)
	}
	// A second run in the same second refuses to overwrite.
	if res := create.Run(ctx, false); res.OK {
		t.Fatalf("overwrote an archive: %+v", res)
	}

	// A damaged copy fails verification.
	raw, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(t.TempDir(), "bad.tar.gz")
	if err := os.WriteFile(bad, raw[:len(raw)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := VerifyArchive(bad); err == nil {
		t.Fatal("truncated archive verified")
	}
}

func TestBackupCreate_RefusesWorkspaceDir(t *testing.T) {
	f := newBackupFixture(t)
	f.cfg.Maintenance.Backups.Dir = filepath.Join(f.ws, "backups")
	create, _ := f.tasks(time.Now())
	if res := create.Run(context.Background(), false); res.OK || !strings.Contains(res.Summary, "inside the workspace") {
		t.Fatalf("create = %+v", res)
	}
}

func TestBackupRotate(t *testing.T) {
	f := newBackupFixture(t)
	now := time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC)
	one := 1
	zero := 0
	f.cfg.Maintenance.Backups.KeepDaily, f.cfg.Maintenance.Backups.KeepWeekly, f.cfg.Maintenance.Backups.KeepMonthly = &one, &zero, &zero
	create, rotate := f.tasks(now)
	ctx := context.Background()

	if err := os.MkdirAll(f.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name string, verified bool) string {
		p := filepath.Join(f.dir, name)
		if err := os.WriteFile(p, []byte("old "+name), 0o600); err != nil {
			t.Fatal(err)
		}
		if verified {
			sum, _ := housekeeping.FileSHA256(p)
			if err := housekeeping.MarkVerified(p, sum); err != nil {
				t.Fatal(err)
			}
		}
		return p
	}
	old1 := write(housekeeping.ArchiveName(now.Add(-48*time.Hour)), true)
	old2 := write(housekeeping.ArchiveName(now.Add(-72*time.Hour)), true)
	unverified := write(housekeeping.ArchiveName(now.Add(-96*time.Hour)), false)
	foreign := write("conduit-backup-manual.tar.gz", true)

	// Newest unverified: nothing is deleted.
	newestBad := write(housekeeping.ArchiveName(now.Add(-time.Hour)), false)
	if res := rotate.Run(ctx, false); !res.OK || len(res.Deleted) != 0 || len(res.Warnings) == 0 {
		t.Fatalf("rotate after an unverified create = %+v", res)
	}
	if err := os.Remove(newestBad); err != nil {
		t.Fatal(err)
	}

	if res := create.Run(ctx, false); !res.OK {
		t.Fatalf("create = %+v", res)
	}
	res := rotate.Run(ctx, true)
	if !res.OK || len(res.Deleted) != 0 || !strings.Contains(res.Summary, "would delete 2") {
		t.Fatalf("dry rotate = %+v", res)
	}
	for _, p := range []string{old1, old2} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("dry run deleted %s", p)
		}
	}
	res = rotate.Run(ctx, false)
	if !res.OK || len(res.Deleted) != 1 || len(res.Deleted[0].IDs) != 2 || res.Deleted[0].Kind != "backup_archive" {
		t.Fatalf("rotate = %+v", res)
	}
	for _, p := range []string{old1, old2, old1 + housekeeping.VerifiedSuffix} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s kept", p)
		}
	}
	for _, p := range []string{unverified, foreign, filepath.Join(f.dir, housekeeping.ArchiveName(now))} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s deleted", p)
		}
	}

	// A newest archive that no longer matches its checksum stops rotation.
	if err := os.WriteFile(filepath.Join(f.dir, housekeeping.ArchiveName(now)), []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res := rotate.Run(ctx, false); res.OK {
		t.Fatalf("rotate over a tampered archive = %+v", res)
	}
}

func TestBackupTasks_InRunnerAndReport(t *testing.T) {
	f := newBackupFixture(t)
	db, err := sql.Open("sqlite", database.BuildDSN(f.cfg.Database.Path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	env := HousekeepingEnv{Cfg: f.cfg, DBPath: f.cfg.Database.Path, DB: db, ConfigPath: f.cfgPath}
	ctx := context.Background()
	r, closeR, err := NewHousekeepingRunner(ctx, env, "cli:test:1", true)
	defer closeR()
	if err != nil {
		t.Fatal(err)
	}
	if r.Audit == nil {
		t.Fatal("no deletion audit")
	}
	// The gateway's kind of run never archives.
	rep, err := r.Run(ctx, housekeeping.Request{Trigger: housekeeping.TriggerScheduler, Host: housekeeping.HostGateway, Tasks: []string{"backup_create"}})
	if err == nil {
		t.Fatalf("gateway ran backup_create: %+v", rep)
	}
	rep, err = r.Run(ctx, housekeeping.Request{Trigger: housekeeping.TriggerCLI, Host: housekeeping.HostCLI})
	if err != nil {
		t.Fatal(err)
	}
	ran := map[string]bool{}
	for _, run := range rep.Runs {
		ran[run.Run.Task] = run.Run.Outcome == housekeeping.OutcomeOK
	}
	if !ran["backup_create"] || !ran["backup_rotate"] {
		t.Fatalf("runs = %+v", rep.Runs)
	}
	report := BuildHousekeepingReport(ctx, env, ReportInput{Runner: r})
	if report.Archives == nil || report.Archives.Count != 1 || report.Archives.NewestVerified == nil {
		t.Fatalf("archives = %+v", report.Archives)
	}
	for _, w := range report.Warnings {
		if strings.HasPrefix(w.Code, "backup_") {
			t.Errorf("warning %+v", w)
		}
	}
}

package maintenance

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/scheduler"
)

func TestBuildConfigReport(t *testing.T) {
	f := newBackupFixture(t)
	now := time.Now().UTC()
	// An unknown key, an old copy and a fresh copy of the config.
	raw, err := os.ReadFile(f.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	doc["maintenace"] = map[string]any{"retention_days": 3}
	raw, _ = json.Marshal(doc)
	if err := os.WriteFile(f.cfgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	oldCopy := f.cfgPath + ".2026-01-01"
	for _, p := range []string{oldCopy, f.cfgPath + ".fresh"} {
		if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := now.Add(-60 * 24 * time.Hour)
	if err := os.Chtimes(oldCopy, old, old); err != nil {
		t.Fatal(err)
	}
	// Cron jobs: disabled long ago, one-shot done, failing, healthy.
	recent := now.Add(-time.Hour)
	jobs := []*scheduler.Job{
		{ID: "job-a", Name: "Job A", Enabled: false, CreatedAt: old, LastRun: &old},
		{ID: "job-b", OneShot: true, Enabled: true, CreatedAt: old, LastRun: &recent},
		{ID: "job-c", Enabled: true, CreatedAt: old, LastRun: &recent, FailureStreak: &scheduler.FailureStreak{Count: 12, Since: old}},
		{ID: "job-d", Enabled: true, CreatedAt: old, LastRun: &recent},
	}
	jraw, _ := json.Marshal(jobs)
	if err := os.WriteFile(filepath.Join(f.ws, "cron_jobs.json"), jraw, 0o600); err != nil {
		t.Fatal(err)
	}
	env := HousekeepingEnv{Cfg: f.cfg, DBPath: f.cfg.Database.Path, ConfigPath: f.cfgPath}
	rep := BuildConfigReport(context.Background(), env, now)
	var lines []string
	for _, fd := range rep.Findings {
		lines = append(lines, fd.Area+":"+fd.Item)
	}
	got := strings.Join(lines, "\n")
	for _, want := range []string{"config:maintenace", "config:" + oldCopy, "cron:job-a (Job A)", "cron:job-b", "cron:job-c"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
	for _, not := range []string{".fresh", "job-d"} {
		if strings.Contains(got, not) {
			t.Errorf("unexpected %q in\n%s", not, got)
		}
	}
}

package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/database"
	"conduit/internal/housekeeping"
	"conduit/internal/maintenance"
)

func resetHousekeepingFlags(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		maintenanceStrict, maintenanceApply, maintenanceSummary, maintenanceFull = false, false, false, false
		maintenanceLeaseWait = 0
	})
}

func countRuns(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", database.BuildDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM housekeeping_runs`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// corruptBrain puts a file that is not a database where the brain belongs,
// so the housekeeping tasks fail on it.
func corruptBrain(t *testing.T, f maintenanceFixture) {
	t.Helper()
	if err := os.WriteFile(config.DeriveBrainDBPath(f.dbPath), bytes.Repeat([]byte("not a database "), 512), 0o600); err != nil {
		t.Fatal(err)
	}
}

// M1: a failing housekeeping task does not fail `maintenance run` (the
// existing tasks succeeded); it is printed as a warning and recorded.
func TestMaintenanceRun_HousekeepingFailureIsAWarning(t *testing.T) {
	f := newMaintenanceFixture(t, config.MaintenanceConfig{RetentionDays: 30})
	useMaintenanceFlags(t, f.cfgPath, "")
	resetHousekeepingFlags(t)
	corruptBrain(t, f)
	out, err := captureMaintenanceStdoutErr(t, func() error { return runMaintenanceTasks(nil, nil) })
	if err != nil {
		t.Fatalf("run failed on a housekeeping task: %v\n%s", err, out)
	}
	for _, want := range []string{"Deleted 4 sessions", "== db_optimize: FAILED", "Warning: housekeeping task db_optimize failed"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	// 4 existing + 4 Phase A + brain_expired_purge, tokens_prune,
	// pairings_prune and the three report-first retention tasks as report
	// runs (backups are off without a dir, session_retention_human is off).
	if n := countRuns(t, f.dbPath); n != 14 {
		t.Fatalf("recorded %d runs, want 14", n)
	}
}

// M1: with --strict the same failure fails the run.
func TestMaintenanceRun_StrictFailsOnHousekeepingFailure(t *testing.T) {
	f := newMaintenanceFixture(t, config.MaintenanceConfig{RetentionDays: 30})
	useMaintenanceFlags(t, f.cfgPath, "")
	resetHousekeepingFlags(t)
	corruptBrain(t, f)
	maintenanceStrict = true
	_, err := captureMaintenanceStdoutErr(t, func() error { return runMaintenanceTasks(nil, nil) })
	if err == nil || !strings.Contains(err.Error(), "db_optimize") {
		t.Fatalf("--strict: %v", err)
	}
}

// M1/M2: when the lease stays held the existing tasks do not run and the
// command fails, naming the holder; nothing is deleted.
func TestMaintenanceRun_LeaseHeldFailsWithoutRunning(t *testing.T) {
	f := newMaintenanceFixture(t, config.MaintenanceConfig{RetentionDays: 30})
	useMaintenanceFlags(t, f.cfgPath, "")
	resetHousekeepingFlags(t)
	db, err := sql.Open("sqlite", database.BuildDSN(f.dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := housekeeping.NewSQLLease(db, housekeeping.LeaseName).Acquire(context.Background(), "gateway:h:1:aa", time.Now(), time.Hour); err != nil {
		t.Fatal(err)
	}
	maintenanceLeaseWait = 20 * time.Millisecond
	_, err = captureMaintenanceStdoutErr(t, func() error { return runMaintenanceTasks(nil, nil) })
	if err == nil || !strings.Contains(err.Error(), "gateway:h:1:aa") {
		t.Fatalf("held lease: %v", err)
	}
	if got := len(sessionKeys(t, f.dbPath)); got != 7 {
		t.Fatalf("sessions deleted without the lease: %d left", got)
	}
}

// M1: a required task that was not run (the run stopped early) fails the
// command; a housekeeping task not run is listed only.
func TestMaintenanceResults_NotRun(t *testing.T) {
	resetHousekeepingFlags(t)
	env := &maintenanceEnv{dbPath: "/tmp/x.db"}
	ok := maintenance.TaskStatus{LastResult: maintenance.TaskResult{Success: true, Message: "fine"}}
	res := &maintenanceOutcome{
		order: []string{"session_cleanup"}, status: map[string]maintenance.TaskStatus{"session_cleanup": ok},
		notRun: []string{"fts_rebuild", "db_optimize"}, stopped: "run budget exhausted",
		required: map[string]bool{"session_cleanup": true, "fts_rebuild": true},
	}
	var buf bytes.Buffer
	err := displayMaintenanceResults(&buf, env, res)
	if err == nil || !strings.Contains(err.Error(), "not run (run budget exhausted): fts_rebuild") {
		t.Fatalf("required not run: %v", err)
	}
	if !strings.Contains(buf.String(), "Not run (run budget exhausted): fts_rebuild, db_optimize") {
		t.Fatalf("output:\n%s", buf.String())
	}
	res.notRun = []string{"db_optimize"}
	buf.Reset()
	if err := displayMaintenanceResults(&buf, env, res); err != nil {
		t.Fatalf("housekeeping task not run failed the command: %v", err)
	}
	// JSON output follows the same exit rule.
	maintenanceJSONOutput = true
	defer func() { maintenanceJSONOutput = false }()
	res.notRun = []string{"fts_rebuild"}
	buf.Reset()
	if err := displayMaintenanceResults(&buf, env, res); err == nil {
		t.Fatal("JSON output: required task not run did not fail")
	}
	var v map[string]any
	if err := json.Unmarshal(buf.Bytes(), &v); err != nil || v["stopped"] != "run budget exhausted" {
		t.Fatalf("json = %s (%v)", buf.String(), err)
	}
}

// M5: maintenance.housekeeping.cli_tasks false runs only the existing tasks.
func TestMaintenanceRun_CLITasksOff(t *testing.T) {
	off := false
	f := newMaintenanceFixture(t, config.MaintenanceConfig{Housekeeping: config.MaintenanceHousekeepingConfig{CLITasks: &off}})
	useMaintenanceFlags(t, f.cfgPath, "")
	resetHousekeepingFlags(t)
	out := captureMaintenanceStdout(t, func() error { return runMaintenanceTasks(nil, nil) })
	if strings.Contains(out, "db_optimize") || strings.Contains(out, "inventory") || !strings.Contains(out, "== session_cleanup") {
		t.Fatalf("cli_tasks false still ran housekeeping tasks:\n%s", out)
	}
}

// `maintenance report` reads only: valid JSON, every task listed, nothing
// recorded; --summary prints the tile block.
func TestMaintenanceReport_ReadOnly(t *testing.T) {
	f := newMaintenanceFixture(t, config.MaintenanceConfig{})
	useMaintenanceFlags(t, f.cfgPath, "")
	resetHousekeepingFlags(t)
	maintenanceJSONOutput = true
	out := captureMaintenanceStdout(t, func() error { return showMaintenanceReport(nil, nil) })
	var rep housekeeping.Report
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("report --json: %v\n%s", err, out)
	}
	if len(rep.Tasks) != 22 || rep.Summary.State == "" || rep.Plans["session_cleanup"] == nil {
		t.Fatalf("report = %+v", rep)
	}
	// Phase C: every retention task says what it would delete, report
	// first (session retention off), and the memos are counted.
	got := map[string]housekeeping.Policy{}
	for _, p := range rep.Retention {
		got[p.Task] = p.Policy
	}
	if got["brain_archive_retention"] != housekeeping.PolicyReport || got["alert_history_retention"] != housekeeping.PolicyReport ||
		got["dlq_retention"] != housekeeping.PolicyReport || got["session_retention_human"] != housekeeping.PolicyOff {
		t.Fatalf("retention = %+v", rep.Retention)
	}
	if _, ok := got["thread_memos"]; !ok {
		t.Fatalf("no thread memo counts: %+v", rep.Retention)
	}
	maintenanceSummary = true
	out = captureMaintenanceStdout(t, func() error { return showMaintenanceReport(nil, nil) })
	var sum housekeeping.Summary
	if err := json.Unmarshal([]byte(out), &sum); err != nil || sum.Headline == "" {
		t.Fatalf("--summary: %s (%v)", out, err)
	}
	maintenanceJSONOutput, maintenanceSummary = false, false
	out = captureMaintenanceStdout(t, func() error { return showMaintenanceReport(nil, nil) })
	for _, want := range []string{"Databases:", "Tasks:", "session_cleanup", "db_integrity", "Warnings:"} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}
	if n := countRuns(t, f.dbPath); n != 0 {
		t.Fatalf("report recorded %d runs", n)
	}
	if got := len(sessionKeys(t, f.dbPath)); got != 7 {
		t.Fatalf("report changed the database: %d sessions", got)
	}
}

// Item 4: a housekeeping task with policy "report" runs as a dry run from
// the CLI (`run` and `run-task`), and "off" does not run in `run`.
func TestMaintenanceRun_TaskPolicyReportAndOff(t *testing.T) {
	f := newMaintenanceFixture(t, config.MaintenanceConfig{Scheduler: config.MaintenanceSchedulerConfig{
		Tasks: map[string]config.MaintenanceTaskConfig{"db_optimize": {Policy: "report"}, "fts_optimize": {Policy: "off"}},
	}})
	useMaintenanceFlags(t, f.cfgPath, "")
	resetHousekeepingFlags(t)
	out := captureMaintenanceStdout(t, func() error { return runMaintenanceTasks(nil, nil) })
	if !strings.Contains(out, "would optimize") || strings.Contains(out, "== fts_optimize") {
		t.Fatalf("policy report/off not applied:\n%s", out)
	}
	out = captureMaintenanceStdout(t, func() error { return runSpecificMaintenanceTask(nil, []string{"db_optimize"}) })
	if !strings.Contains(out, "would optimize") {
		t.Fatalf("run-task of a report task ran for real:\n%s", out)
	}
}

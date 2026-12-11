package maintenance

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/database"
	"conduit/internal/housekeeping"
)

// Phase C retention over gateway.db: alert_history and ingest_dlq through
// the real migrations, the real stored timestamp formats and the runner.

// retentionTask returns the named task built for db, its clock at testNow.
func retentionTask(t *testing.T, db *sql.DB, path, name string) housekeeping.Task {
	t.Helper()
	env := HousekeepingEnv{Cfg: config.Default(), DBPath: path, DB: db}
	for _, task := range env.RetentionTasks(&housekeeping.DBCare{Targets: func() []housekeeping.DBTarget { return nil }}) {
		if task.Spec().Name != name {
			continue
		}
		switch tt := task.(type) {
		case *housekeeping.TableRetention:
			tt.Now = func() time.Time { return testNow }
		case *HumanRetention:
			tt.Now = func() time.Time { return testNow }
		}
		return task
	}
	t.Fatalf("no task %s", name)
	return nil
}

// fileBytes is the database file and its WAL, for "a dry run wrote
// nothing".
func fileBytes(t *testing.T, path string) []byte {
	t.Helper()
	main, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	wal, _ := os.ReadFile(path + "-wal")
	return append(main, wal...)
}

// seedDLQ writes dead letters as the gateway does (dropped_at from
// CURRENT_TIMESTAMP's layout) at the given ages, plus one whose time
// cannot be read. It returns the ids by age label.
func seedDLQ(t *testing.T, db *sql.DB) map[string]int64 {
	t.Helper()
	ids := map[string]int64{}
	for label, dropped := range map[string]string{
		"old40":   daysAgo(40).Format("2006-01-02 15:04:05"),
		"old31":   daysAgo(31).Format("2006-01-02 15:04:05"),
		"new10":   daysAgo(10).Format("2006-01-02 15:04:05"),
		"new29":   daysAgo(29).Format("2006-01-02 15:04:05"),
		"garbage": "not a time",
	} {
		res, err := db.Exec(`INSERT INTO ingest_dlq (channel_id, user_id, session_key, text, reason, dropped_at)
			VALUES ('telegram', '123456789', 'telegram_123456789_x', 'synthetic dropped text', 'backpressure', ?)`, dropped)
		if err != nil {
			t.Fatal(err)
		}
		ids[label], _ = res.LastInsertId()
	}
	return ids
}

func TestDLQRetention_DryRunPolicyReportAndApply(t *testing.T) {
	db, path := openGatewayDB(t)
	ctx := context.Background()
	ids := seedDLQ(t, db)
	task := retentionTask(t, db, path, TaskDLQRetention)
	if s := task.Spec(); !s.Destructive || !s.DryRun || s.Policy != housekeeping.PolicyReport || s.Host != housekeeping.HostCLI {
		t.Fatalf("spec = %+v", s)
	}

	// Plan (the report) and dry run: counts, nothing deleted, file unchanged.
	before := fileBytes(t, path)
	plan := task.(housekeeping.RetentionPlanner).Plan(ctx)
	if plan.Rows != 5 || plan.Eligible != 2 || plan.Kept != 1 || plan.Days != 30 || plan.OldestAgeDays != 40 {
		t.Fatalf("plan = %+v", plan)
	}
	res := task.Run(ctx, true)
	if !res.OK || len(res.Deleted) != 0 || !strings.Contains(res.Summary, "would delete 2 of 5") {
		t.Fatalf("dry = %+v", res)
	}
	if !bytes.Equal(before, fileBytes(t, path)) {
		t.Fatal("a dry run changed the database file")
	}

	// Policy report through the runner: a recorded dry run, nothing gone.
	if err := housekeeping.EnsureSchema(ctx, db); err != nil {
		t.Fatal(err)
	}
	reg := housekeeping.NewRegistry()
	if err := reg.Register(task); err != nil {
		t.Fatal(err)
	}
	logs := t.TempDir()
	r := &housekeeping.Runner{Registry: reg, History: housekeeping.NewSQLHistory(db), Holder: "cli:test:1",
		Audit: housekeeping.NewDeletionLog(logs)}
	rep, err := r.Run(ctx, housekeeping.Request{Trigger: housekeeping.TriggerCLI, Host: housekeeping.HostCLI})
	if err != nil || len(rep.Runs) != 1 || !rep.Runs[0].Run.DryRun || rep.Runs[0].Run.Removed != 0 {
		t.Fatalf("report-policy run = %+v, %v", rep, err)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM ingest_dlq`); n != 5 {
		t.Fatalf("policy report deleted rows: %d left", n)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM housekeeping_runs WHERE task = ? AND dry_run = 1`, TaskDLQRetention); n != 1 {
		t.Fatalf("recorded dry runs = %d", n)
	}
	// --apply is refused while the policy is report.
	if _, err := r.Run(ctx, housekeeping.Request{Trigger: housekeeping.TriggerCLI, Tasks: []string{TaskDLQRetention}, Apply: true}); err == nil {
		t.Fatal("apply with policy report accepted")
	}

	// Policy on: exactly the rows past 30 days go, in batches.
	task.(*housekeeping.TableRetention).BatchSize = 1
	r.Overrides = map[string]housekeeping.Override{TaskDLQRetention: {Policy: housekeeping.PolicyOn}}
	rep, err = r.Run(ctx, housekeeping.Request{Trigger: housekeeping.TriggerCLI, Tasks: []string{TaskDLQRetention}, Apply: true})
	if err != nil || len(rep.Runs) != 1 || rep.Runs[0].Run.DryRun || rep.Runs[0].Run.Removed != 2 {
		t.Fatalf("apply = %+v, %v", rep, err)
	}
	if !strings.Contains(rep.Runs[0].Run.Summary, "2 batch(es)") {
		t.Fatalf("not batched: %s", rep.Runs[0].Run.Summary)
	}
	for label, id := range ids {
		gone := count(t, db, `SELECT COUNT(*) FROM ingest_dlq WHERE id = ?`, id) == 0
		if want := strings.HasPrefix(label, "old"); gone != want {
			t.Errorf("%s: gone = %v, want %v", label, gone, want)
		}
	}
	// The audit holds the two row ids and nothing of the dropped text.
	audit, err := os.ReadFile(filepath.Join(logs, housekeeping.DeletionLogFile))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`"ids":\["\d+","\d+"\]`).Match(audit) || strings.Contains(string(audit), "synthetic") ||
		strings.Contains(string(audit), "123456789") {
		t.Fatalf("audit = %s", audit)
	}
}

// alert_history.fired_at is bound as a time.Time by the heartbeat auditor,
// which the driver stores as Go's time.String(): it does not compare as
// text with a cutoff, so the task parses it.
func TestAlertHistoryRetention_RealStoredFormat(t *testing.T) {
	db, path := openGatewayDB(t)
	ctx := context.Background()
	for _, at := range []time.Time{daysAgo(400), daysAgo(366).In(time.FixedZone("X", -8*3600)), daysAgo(364), daysAgo(1)} {
		if _, err := db.Exec(`INSERT INTO alert_history (fired_at, alert_type, severity, message) VALUES (?, 'check', 'warning', 'synthetic alert')`, at.UTC()); err != nil {
			t.Fatal(err)
		}
	}
	// Text in another zone (judged in Go, not SQL), old enough.
	if _, err := db.Exec(`INSERT INTO alert_history (fired_at, alert_type, severity, message) VALUES (?, 'check', 'warning', 'synthetic alert')`,
		daysAgo(500).In(time.FixedZone("X", -8*3600)).Format("2006-01-02 15:04:05 -0700 MST")); err != nil {
		t.Fatal(err)
	}
	// The default-written form (CURRENT_TIMESTAMP) too.
	if _, err := db.Exec(`INSERT INTO alert_history (alert_type, severity, message) VALUES ('check', 'warning', 'synthetic alert')`); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := db.QueryRow(`SELECT CAST(fired_at AS TEXT) FROM alert_history ORDER BY id LIMIT 1`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if _, ok := database.ParseStoredTime(stored); !ok {
		t.Fatalf("stored fired_at %q does not parse", stored)
	}
	task := retentionTask(t, db, path, TaskAlertHistoryRetention)
	if p := task.(housekeeping.RetentionPlanner).Plan(ctx); p.Rows != 6 || p.Eligible != 3 || p.Days != 365 || p.OldestAgeDays != 500 {
		t.Fatalf("plan = %+v (stored %q)", p, stored)
	}
	res := task.Run(ctx, false)
	if !res.OK || res.Removed != 3 || len(res.Deleted) != 1 || len(res.Deleted[0].IDs) != 3 {
		t.Fatalf("apply = %+v", res)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM alert_history`); n != 3 {
		t.Fatalf("left %d rows, want 3", n)
	}
}

// A database held by another writer: the task gives up at its timeout
// (plus at most one busy timeout) instead of waiting for the lock, and
// deletes nothing.
func TestTableRetention_BusyDatabaseDoesNotHang(t *testing.T) {
	db, path := openGatewayDB(t)
	ctx := context.Background()
	seedDLQ(t, db)
	other, err := sql.Open("sqlite", database.BuildDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	conn, err := other.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(context.Background(), `ROLLBACK`) //nolint:errcheck

	task := retentionTask(t, db, path, TaskDLQRetention)
	reg := housekeeping.NewRegistry()
	if err := reg.Register(task); err != nil {
		t.Fatal(err)
	}
	r := &housekeeping.Runner{Registry: reg, Holder: "cli:test:1", TaskTimeout: time.Second,
		Overrides: map[string]housekeeping.Override{TaskDLQRetention: {Policy: housekeeping.PolicyOn}}}
	start := time.Now()
	rep, err := r.Run(ctx, housekeeping.Request{Trigger: housekeeping.TriggerCLI, Tasks: []string{TaskDLQRetention}, Apply: true})
	elapsed := time.Since(start)
	if err != nil || len(rep.Runs) != 1 || rep.Runs[0].Run.Outcome != housekeeping.OutcomeFailed {
		t.Fatalf("run = %+v, %v", rep, err)
	}
	// 1 s task timeout + the 5 s busy timeout of one attempt + slack.
	if elapsed > 9*time.Second {
		t.Fatalf("busy database held the task for %v", elapsed)
	}
	if _, err := conn.ExecContext(ctx, `ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM ingest_dlq`); n != 5 {
		t.Fatalf("rows deleted under a busy database: %d left", n)
	}
}

// An install that changes no config: every retention task is report (or
// off) and a due run deletes nothing.
func TestRetention_DefaultConfigDeletesNothing(t *testing.T) {
	db, path := openGatewayDB(t)
	ctx := context.Background()
	seedDLQ(t, db)
	if _, err := db.Exec(`INSERT INTO alert_history (fired_at, alert_type, severity, message) VALUES (?, 'check', 'warning', 'synthetic')`, daysAgo(900)); err != nil {
		t.Fatal(err)
	}
	addSession(t, db, "telegram_123456789_aaaa", daysAgo(5000))
	if err := housekeeping.EnsureSchema(ctx, db); err != nil {
		t.Fatal(err)
	}
	env := HousekeepingEnv{Cfg: config.Default(), DBPath: path, DB: db}
	reg := housekeeping.NewRegistry()
	for _, task := range env.RetentionTasks(&housekeeping.DBCare{Targets: func() []housekeeping.DBTarget { return nil }}) {
		if task.Spec().Policy == housekeeping.PolicyOn {
			t.Errorf("%s defaults to on", task.Spec().Name)
		}
		if err := reg.Register(task); err != nil {
			t.Fatal(err)
		}
	}
	r := &housekeeping.Runner{Registry: reg, History: housekeeping.NewSQLHistory(db), Holder: "cli:test:1"}
	rep, err := r.Run(ctx, housekeeping.Request{Trigger: housekeeping.TriggerCLI, Host: housekeeping.HostCLI})
	if err != nil || rep.Failed() != 0 {
		t.Fatalf("run = %+v, %v", rep, err)
	}
	for _, tr := range rep.Runs {
		if !tr.Run.DryRun || tr.Run.Removed != 0 {
			t.Errorf("%s ran for real: %+v", tr.Spec.Name, tr.Run)
		}
	}
	if count(t, db, `SELECT COUNT(*) FROM ingest_dlq`) != 5 || count(t, db, `SELECT COUNT(*) FROM alert_history`) != 1 ||
		count(t, db, `SELECT COUNT(*) FROM sessions`) != 1 {
		t.Fatal("a default install deleted rows")
	}
}

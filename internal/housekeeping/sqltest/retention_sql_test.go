package sqltest

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"conduit/internal/housekeeping"
)

// brainWithArchive writes a brain.db whose brain_archive has the brain
// migrations' schema, with rows archived the way every brain writer does
// (datetime('now', ...)): agesDays old, one key each, plus a row whose
// archived_at is not a SQLite time (kept).
func brainWithArchive(t *testing.T, path string, agesDays ...int) {
	t.Helper()
	mkdirFor(t, path)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE brain_archive (
		key TEXT PRIMARY KEY, value TEXT NOT NULL, source TEXT DEFAULT '', tier TEXT DEFAULT 'longterm',
		salience REAL DEFAULT 0.0, archived_at DATETIME DEFAULT (datetime('now')), reason TEXT DEFAULT '')`); err != nil {
		t.Fatal(err)
	}
	for i, d := range agesDays {
		if _, err := db.Exec(`INSERT INTO brain_archive (key, value, reason, archived_at) VALUES (?, 'synthetic memory', 'cold', datetime('now', ?))`,
			"projects.alpha."+string(rune('a'+i)), "-"+strconv.Itoa(d)+" days"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO brain_archive (key, value, archived_at) VALUES ('projects.odd', 'synthetic', '2020-01-01 00:00:00 +0000 UTC')`); err != nil {
		t.Fatal(err)
	}
}

func archiveCount(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM brain_archive`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func archiveFixture(t *testing.T) (care *housekeeping.DBCare, owner, alpha, beta string) {
	dir := t.TempDir()
	owner = filepath.Join(dir, "brain.db")
	alpha = filepath.Join(dir, "members", "m_alpha", "brain.db")
	beta = filepath.Join(dir, "members", "m_beta", "brain.db")
	brainWithArchive(t, owner, 400, 181, 179, 1)
	brainWithArchive(t, alpha, 200, 10)
	// beta: a brain from before migration 2 (no brain_archive): skipped.
	mkdirFor(t, beta)
	if db, err := sql.Open("sqlite", beta); err == nil {
		_, _ = db.Exec(`CREATE TABLE brain_ltm (key TEXT PRIMARY KEY, value TEXT)`)
		db.Close()
	}
	care = &housekeeping.DBCare{Open: opener, Targets: func() []housekeeping.DBTarget {
		return []housekeeping.DBTarget{
			{Name: "gateway", Kind: housekeeping.KindGateway, Path: filepath.Join(dir, "gateway.db")}, // not a brain: never touched
			{Name: "brain", Kind: housekeeping.KindBrain, Path: owner},
			{Name: "member_brain:m_alpha", Kind: housekeeping.KindMemberBrain, Path: alpha, Member: "m_alpha"},
			{Name: "member_brain:m_beta", Kind: housekeeping.KindMemberBrain, Path: beta, Member: "m_beta"},
		}
	}}
	return care, owner, alpha, beta
}

func TestBrainArchiveRetention_DryRunReportAndApply(t *testing.T) {
	care, owner, alpha, _ := archiveFixture(t)
	ctx := context.Background()
	task := &housekeeping.BrainArchiveRetentionTask{Care: care, Days: housekeeping.DefaultBrainArchiveDays}
	reg := housekeeping.NewRegistry()
	if err := reg.Register(task); err != nil {
		t.Fatal(err)
	}

	// Plan and dry run: counts only, files unchanged.
	before := [][]byte{readFile(t, owner), readFile(t, alpha)}
	p := task.Plan(ctx)
	// owner 5 rows (400, 181 eligible; 179, 1 newer; one unreadable),
	// alpha 3 rows (200 eligible; 10 newer; one unreadable).
	if p.Rows != 8 || p.Eligible != 3 || p.Kept != 2 || p.OldestAgeDays < 399 || p.Error != "" {
		t.Fatalf("plan = %+v", p)
	}
	res := task.Run(ctx, true)
	if !res.OK || len(res.Deleted) != 0 || !strings.Contains(res.Summary, "would delete 3 ") {
		t.Fatalf("dry = %+v", res)
	}
	if !bytes.Equal(before[0], readFile(t, owner)) || !bytes.Equal(before[1], readFile(t, alpha)) {
		t.Fatal("a dry run changed a brain file")
	}

	// Policy report through the runner: a recorded dry run.
	gw, _ := gatewayDB(t)
	logs := t.TempDir()
	r := &housekeeping.Runner{Registry: reg, History: housekeeping.NewSQLHistory(gw), Holder: "cli:test:1",
		Audit: housekeeping.NewDeletionLog(logs)}
	rep, err := r.Run(ctx, housekeeping.Request{Trigger: housekeeping.TriggerCLI})
	if err != nil || len(rep.Runs) != 1 || !rep.Runs[0].Run.DryRun || archiveCount(t, owner) != 5 {
		t.Fatalf("policy report = %+v, %v", rep, err)
	}

	// Policy on, batches of one: exactly the rows past 180 days.
	task.BatchSize = 1
	r.Overrides = map[string]housekeeping.Override{"brain_archive_retention": {Policy: housekeeping.PolicyOn}}
	rep, err = r.Run(ctx, housekeeping.Request{Trigger: housekeeping.TriggerCLI, Tasks: []string{"brain_archive_retention"}, Apply: true})
	if err != nil || len(rep.Runs) != 1 || rep.Runs[0].Run.Removed != 3 || rep.Runs[0].Run.Outcome != housekeeping.OutcomeOK {
		t.Fatalf("apply = %+v, %v", rep, err)
	}
	if archiveCount(t, owner) != 3 || archiveCount(t, alpha) != 2 {
		t.Fatalf("left: owner %d alpha %d", archiveCount(t, owner), archiveCount(t, alpha))
	}
	if !strings.Contains(rep.Runs[0].Run.Summary, "deleted 3 brain_archive rows") {
		t.Fatalf("summary = %s", rep.Runs[0].Run.Summary)
	}
	if outs, ok := rep.Runs[0].Result.Details.([]housekeeping.DBOutcome); !ok || len(outs) != 2 ||
		!strings.Contains(outs[0].Detail, "deleted 2 of 5 archived entries in 2 batch(es)") {
		t.Fatalf("outcomes = %+v", rep.Runs[0].Result.Details)
	}

	// Members folded: no member id or path in the history; the audit
	// holds row ids only.
	var summary, details string
	if err := gw.QueryRow(`SELECT summary, COALESCE(details, '') FROM housekeeping_runs WHERE task = 'brain_archive_retention' AND dry_run = 0`).Scan(&summary, &details); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{summary, details} {
		if strings.Contains(s, "m_alpha") || strings.Contains(s, "members") || strings.Contains(s, "projects.") {
			t.Fatalf("history leaks: %s", s)
		}
	}
	audit := string(readFile(t, filepath.Join(logs, housekeeping.DeletionLogFile)))
	if strings.Contains(audit, "projects.") || strings.Contains(audit, "synthetic") || strings.Contains(audit, "m_alpha") {
		t.Fatalf("audit holds content: %s", audit)
	}
	if !regexp.MustCompile(`"kind":"brain_archive_entry","count":2,"ids":\["\d+","\d+"\]`).MatchString(audit) ||
		!regexp.MustCompile(`"kind":"member_brain_archive_entry","count":1,"ids":\["\d+"\]`).MatchString(audit) {
		t.Fatalf("audit = %s", audit)
	}
	// No brain migration ran.
	db, _ := sql.Open("sqlite", alpha)
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'brain_migrations'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("brain migrations ran (%d, %v)", n, err)
	}
}

// A row re-archived after the plan (INSERT OR REPLACE: new time, possibly
// the old rowid) is not deleted: the delete re-checks the age.
func TestBrainArchiveRetention_RecheckAge(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "brain.db")
	brainWithArchive(t, path, 400)
	db, err := opener(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cutoff := time.Now().UTC().AddDate(0, 0, -180).Format("2006-01-02 15:04:05")
	var id int64
	if err := db.QueryRow(`SELECT rowid FROM brain_archive WHERE key = 'projects.alpha.a'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE brain_archive SET archived_at = datetime('now') WHERE rowid = ?`, id); err != nil {
		t.Fatal(err)
	}
	got, _, err := housekeeping.DeleteByIDs(context.Background(), db, "brain_archive", "rowid", []int64{id}, 10,
		`julianday(archived_at) < julianday(?)`, cutoff)
	if err != nil || len(got) != 0 {
		t.Fatalf("deleted %v, %v", got, err)
	}
}

// A brain held by another writer: the task fails within its timeout plus
// one busy timeout and deletes nothing.
func TestBrainArchiveRetention_BusyDoesNotHang(t *testing.T) {
	care, owner, _, _ := archiveFixture(t)
	ctx := context.Background()
	other, err := opener(owner)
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
	task := &housekeeping.BrainArchiveRetentionTask{Care: care, Days: 180}
	reg := housekeeping.NewRegistry()
	if err := reg.Register(task); err != nil {
		t.Fatal(err)
	}
	r := &housekeeping.Runner{Registry: reg, Holder: "cli:test:1", TaskTimeout: time.Second,
		Overrides: map[string]housekeeping.Override{"brain_archive_retention": {Policy: housekeeping.PolicyOn}}}
	start := time.Now()
	rep, err := r.Run(ctx, housekeeping.Request{Trigger: housekeeping.TriggerCLI, Tasks: []string{"brain_archive_retention"}, Apply: true})
	if elapsed := time.Since(start); elapsed > 9*time.Second {
		t.Fatalf("held for %v", elapsed)
	}
	if err != nil || len(rep.Runs) != 1 || rep.Runs[0].Run.Outcome != housekeeping.OutcomeFailed {
		t.Fatalf("run = %+v, %v", rep, err)
	}
	if _, err := conn.ExecContext(ctx, `ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	if archiveCount(t, owner) != 5 {
		t.Fatal("rows deleted from a busy brain")
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

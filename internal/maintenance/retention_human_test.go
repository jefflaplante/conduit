package maintenance

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/database"
	"conduit/internal/housekeeping"
	"conduit/internal/sessions"
)

// humanFixture is a gateway.db with human sessions of every kind the task
// must tell apart, and a search.db mirror.
type humanFixture struct {
	db         *sql.DB
	path       string
	searchPath string
	task       *HumanRetention
}

func stampPrincipal(t *testing.T, db *sql.DB, key, p string) {
	t.Helper()
	mustExec(t, db, `UPDATE sessions SET context = json_set(COALESCE(NULLIF(context, ''), '{}'), '$.principal', ?) WHERE key = ?`, p, key)
}

func sessionsTables(t *testing.T, db *sql.DB) sessions.DependentTables {
	t.Helper()
	tb, err := sessions.DetectDependentTables(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	return tb
}

func newHumanFixture(t *testing.T) humanFixture {
	t.Helper()
	db, path := openGatewayDB(t)
	old, recent := daysAgo(40), daysAgo(10)
	for key, at := range map[string]string{
		"telegram_111_old":    database.FormatStoredTime(old),    // deleted
		"telegram_111_owner":  database.FormatStoredTime(old),    // stamped owner: deleted
		"telegram_111_recent": database.FormatStoredTime(recent), // newer than 30 days
		"telegram_222_thread": database.FormatStoredTime(old),    // a thread's session
		"telegram_222_home":   database.FormatStoredTime(old),    // Main's home session
		"telegram_222_topic":  database.FormatStoredTime(old),    // a topic's session
		"telegram_333_busy":   database.FormatStoredTime(old),    // a turn in progress
		"telegram_444_bad":    "not a time",                      // unreadable
		"telegram_555_member": database.FormatStoredTime(old),    // a member's
		"telegram_555_system": database.FormatStoredTime(old),    // the system principal's
		"web_1_old":           database.FormatStoredTime(daysAgo(70)),
		"web_2_mid":           database.FormatStoredTime(daysAgo(50)),
		"tui_555_old":         database.FormatStoredTime(daysAgo(900)), // prefix not configured
		"cron_job_1":          database.FormatStoredTime(daysAgo(900)), // automated
		"topic_abc":           database.FormatStoredTime(daysAgo(900)),
	} {
		addSessionRaw(t, db, key, at)
	}
	stampPrincipal(t, db, "telegram_111_owner", "owner")
	stampPrincipal(t, db, "telegram_555_member", "m_alpha")
	stampPrincipal(t, db, "telegram_555_system", "system")
	// An old session whose last message is recent is recent.
	addSession(t, db, "telegram_111_talking", old)
	addMessage(t, db, "telegram_111_talking", "synthetic", database.FormatStoredTime(recent))
	// The one to delete has messages (one in Go's time.String layout),
	// a saved surface and a dead letter.
	addMessage(t, db, "telegram_111_old", "synthetic secret text", database.FormatStoredTime(old))
	addMessage(t, db, "telegram_111_old", "synthetic reply", goString(old))
	mustExec(t, db, `INSERT INTO surface_sessions (session_key, snapshot) VALUES ('telegram_111_old', '{}')`)
	mustExec(t, db, `INSERT INTO ingest_dlq (channel_id, session_key, text, reason) VALUES ('telegram', 'telegram_111_old', 'synthetic', 'x')`)
	mustExec(t, db, `INSERT INTO threads (id, principal, session_key, home_session_key, main, created_at, updated_at)
		VALUES ('t-1', 'owner', 'telegram_222_thread', '', 0, 'x', 'x'), ('main', 'owner', 'tui_main', 'telegram_222_home', 1, 'x', 'x')`)
	mustExec(t, db, `INSERT INTO topics (slug, name, session_key) VALUES ('alpha', 'Alpha', 'telegram_222_topic')`)

	searchPath := filepath.Join(filepath.Dir(path), "gateway.search.db")
	sdb, err := sql.Open("sqlite", database.BuildDSN(searchPath))
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, sdb, `CREATE VIRTUAL TABLE messages_fts USING fts5(message_id UNINDEXED, session_key UNINDEXED, role UNINDEXED, content)`)
	mustExec(t, sdb, `INSERT INTO messages_fts VALUES ('a', 'telegram_111_old', 'user', 'synthetic'), ('b', 'telegram_111_recent', 'user', 'synthetic')`)
	sdb.Close()

	env := HousekeepingEnv{Cfg: config.Default(), DBPath: path, DB: db}
	return humanFixture{db: db, path: path, searchPath: searchPath, task: &HumanRetention{
		DB: db, Prefixes: map[string]int{"telegram_": 30, "web_": 60},
		SearchPath: searchPath, OpenSearch: OpenCareDB,
		Busy:   func(key string) bool { return key == "telegram_333_busy" },
		Backup: env.retentionBackup,
		Now:    func() time.Time { return testNow },
	}}
}

const humanSessions = 16

func TestHumanRetention_OffAndUnconfiguredDeleteNothing(t *testing.T) {
	f := newHumanFixture(t)
	if s := f.task.Spec(); s.Policy != housekeeping.PolicyOff || !s.Destructive || !s.DryRun {
		t.Fatalf("spec = %+v", s)
	}
	f.task.Prefixes = nil
	res := f.task.Run(context.Background(), false)
	if !res.OK || len(res.Deleted) != 0 || !strings.Contains(res.Summary, "kept forever") {
		t.Fatalf("unconfigured = %+v", res)
	}
	if p := f.task.Plan(context.Background()); p.Configured || p.Eligible != 0 {
		t.Fatalf("unconfigured plan = %+v", p)
	}
	// Off by default: a due run never picks it, even configured, and
	// run-task --apply is refused.
	f.task.Prefixes = map[string]int{"telegram_": 30}
	reg := housekeeping.NewRegistry()
	if err := reg.Register(f.task); err != nil {
		t.Fatal(err)
	}
	r := &housekeeping.Runner{Registry: reg, Holder: "cli:test:1"}
	rep, err := r.Run(context.Background(), housekeeping.Request{Trigger: housekeeping.TriggerCLI})
	if err != nil || len(rep.Runs) != 0 {
		t.Fatalf("due run with policy off = %+v, %v", rep, err)
	}
	if _, err := r.Run(context.Background(), housekeeping.Request{Trigger: housekeeping.TriggerCLI,
		Tasks: []string{TaskHumanRetention}, Apply: true}); err == nil || !strings.Contains(err.Error(), "policy") {
		t.Fatalf("run-task --apply under policy off: %v", err)
	}
	if n := count(t, f.db, `SELECT COUNT(*) FROM sessions`); n != humanSessions {
		t.Fatalf("sessions = %d", n)
	}
}

func TestHumanRetention_PlanDryRunAndApply(t *testing.T) {
	f := newHumanFixture(t)
	ctx := context.Background()
	p := f.task.Plan(ctx)
	// Eligible: telegram_111_old, telegram_111_owner (40 d > 30) and
	// web_1_old (70 d > 60). Kept past their age: thread, home, topic,
	// busy, unreadable, member, not_owner.
	if !p.Configured || p.Eligible != 3 || p.Kept != 7 || p.MemberSessions != 1 || p.OldestAgeDays != 70 || p.Error != "" {
		t.Fatalf("plan = %+v", p)
	}
	for _, want := range []string{"thread 1", "home 1", "topic 1", "busy 1", "unreadable 1", "member 1", "not_owner 1", "prefix#1 30d: 2", "prefix#2 60d: 1"} {
		if !strings.Contains(p.Detail, want) {
			t.Errorf("plan detail %q lacks %q", p.Detail, want)
		}
	}
	if strings.Contains(p.Detail, "telegram") || strings.Contains(p.Detail, "web_") {
		t.Errorf("plan names a prefix: %s", p.Detail)
	}
	if res := f.task.Run(ctx, true); !res.OK || len(res.Deleted) != 0 || count(t, f.db, `SELECT COUNT(*) FROM sessions`) != humanSessions {
		t.Fatalf("dry run = %+v", res)
	}

	res := f.task.Run(ctx, false)
	if !res.OK || res.Removed != 3 || len(res.Warnings) != 0 {
		t.Fatalf("apply = %+v", res)
	}
	// A VACUUM INTO backup was written first (backups not configured).
	if b, _ := filepath.Glob(f.path + ".backup.*"); len(b) != 1 || !strings.Contains(res.Summary, "backup: VACUUM INTO") {
		t.Fatalf("backup %v, summary %s", b, res.Summary)
	}
	for _, key := range []string{"telegram_111_old", "telegram_111_owner", "web_1_old"} {
		if count(t, f.db, `SELECT COUNT(*) FROM sessions WHERE key = ?`, key) != 0 {
			t.Errorf("%s kept", key)
		}
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM messages WHERE session_key = 'telegram_111_old'`,
		`SELECT COUNT(*) FROM surface_sessions WHERE session_key = 'telegram_111_old'`,
		`SELECT COUNT(*) FROM ingest_dlq WHERE session_key = 'telegram_111_old'`,
		`SELECT COUNT(*) FROM messages_fts WHERE session_key = 'telegram_111_old'`,
	} {
		if n := count(t, f.db, q); n != 0 {
			t.Errorf("%s = %d", q, n)
		}
	}
	if n := count(t, f.db, `SELECT COUNT(*) FROM sessions`); n != humanSessions-3 {
		t.Fatalf("sessions left = %d", n)
	}
	sdb, err := OpenCareDB(f.searchPath)
	if err != nil {
		t.Fatal(err)
	}
	defer sdb.Close()
	if n := count(t, sdb, `SELECT COUNT(*) FROM messages_fts`); n != 1 {
		t.Fatalf("search rows left = %d, want 1", n)
	}
	if len(res.Deleted) != 1 || len(res.Deleted[0].IDs) != 3 {
		t.Fatalf("deleted = %+v", res.Deleted)
	}
	for _, id := range res.Deleted[0].IDs {
		if !strings.HasPrefix(id, "session_") || strings.Contains(id, "telegram") || strings.Contains(id, "111") {
			t.Errorf("audit id %q", id)
		}
	}
	if strings.Contains(res.Summary, "telegram") || strings.Contains(fmt.Sprint(res.Details), "telegram") {
		t.Errorf("summary or details name a session or prefix: %s %v", res.Summary, res.Details)
	}
}

// A session that changes between the plan and its transaction is skipped.
func TestHumanRetention_RecheckSkipsChanged(t *testing.T) {
	f := newHumanFixture(t)
	ctx := context.Background()
	hp, err := f.task.plan(ctx)
	if err != nil || len(hp.candidates) != 3 {
		t.Fatalf("plan = %+v, %v", hp, err)
	}
	addMessage(t, f.db, "telegram_111_old", "synthetic new", database.FormatStoredTime(testNow))
	mustExec(t, f.db, `INSERT INTO threads (id, principal, session_key, created_at, updated_at) VALUES ('t-2', 'owner', 'web_1_old', 'x', 'x')`)
	stampPrincipal(t, f.db, "telegram_111_owner", "m_beta") // json_set: a re-stamp in the test only
	out, err := f.task.execute(ctx, hp.candidates)
	if err != nil || len(out.deleted) != 0 || out.skipped != 3 {
		t.Fatalf("outcome %+v, %v", out, err)
	}
	if n := count(t, f.db, `SELECT COUNT(*) FROM sessions`); n != humanSessions {
		t.Fatalf("sessions = %d", n)
	}
}

// The gateway is running: the CLI records a dry run and deletes nothing.
func TestHumanRetention_GatewayRunningIsDry(t *testing.T) {
	f := newHumanFixture(t)
	f.task.GatewayRunning = func() bool { return true }
	reg := housekeeping.NewRegistry()
	if err := reg.Register(f.task); err != nil {
		t.Fatal(err)
	}
	r := &housekeeping.Runner{Registry: reg, Holder: "cli:test:1",
		Overrides: map[string]housekeeping.Override{TaskHumanRetention: {Policy: housekeeping.PolicyOn}}}
	rep, err := r.Run(context.Background(), housekeeping.Request{Trigger: housekeeping.TriggerCLI, Tasks: []string{TaskHumanRetention}, Apply: true})
	if err != nil || len(rep.Runs) != 1 || !rep.Runs[0].Run.DryRun || !strings.Contains(rep.Runs[0].Run.Summary, "not run (gateway running") {
		t.Fatalf("run = %+v, %v", rep, err)
	}
	if n := count(t, f.db, `SELECT COUNT(*) FROM sessions`); n != humanSessions {
		t.Fatalf("sessions = %d", n)
	}
}

// No backup possible: nothing is deleted.
func TestHumanRetention_RefusesWithoutBackup(t *testing.T) {
	f := newHumanFixture(t)
	f.task.Backup = func(context.Context) (string, error) { return "", fmt.Errorf("disk full") }
	res := f.task.Run(context.Background(), false)
	if res.OK || !strings.Contains(res.Summary, "without a backup") {
		t.Fatalf("res = %+v", res)
	}
	if n := count(t, f.db, `SELECT COUNT(*) FROM sessions`); n != humanSessions {
		t.Fatalf("sessions = %d", n)
	}
}

// bigSession adds an old owner session with n messages.
func bigSession(t *testing.T, db *sql.DB, key string, n int) {
	t.Helper()
	addSession(t, db, key, daysAgo(40))
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		ts := database.FormatStoredTime(daysAgo(41).Add(time.Duration(i) * time.Second))
		if _, err := tx.Exec(`INSERT INTO messages (id, session_key, role, content, timestamp) VALUES (?, ?, 'user', 'synthetic', ?)`,
			fmt.Sprintf("%s-%05d", key, i), key, ts); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// H1: a session with more messages than one transaction's budget is
// deleted over several transactions, oldest first; a concurrent writer
// never waits long for the lock.
func TestHumanRetention_MessageBudgetAndConcurrentWriter(t *testing.T) {
	db, path := openGatewayDB(t)
	bigSession(t, db, "web_big", 1200)
	addSession(t, db, "web_writer", testNow)
	env := HousekeepingEnv{Cfg: config.Default(), DBPath: path, DB: db}
	task := &HumanRetention{DB: db, Prefixes: map[string]int{"web_": 30}, Backup: env.retentionBackup,
		Now: func() time.Time { return testNow }, MessageBudget: 100} // the default yield

	stop := make(chan struct{})
	var (
		wg      sync.WaitGroup
		maxWait time.Duration
		writes  int
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			start := time.Now()
			if _, err := db.Exec(`INSERT INTO messages (id, session_key, role, content, timestamp) VALUES (?, 'web_writer', 'user', 'synthetic', ?)`,
				fmt.Sprintf("w-%d", i), database.FormatStoredTime(testNow)); err != nil {
				t.Errorf("writer: %v", err)
				return
			}
			maxWait, writes = max(maxWait, time.Since(start)), writes+1
			time.Sleep(2 * time.Millisecond)
		}
	}()
	res := task.Run(context.Background(), false)
	close(stop)
	wg.Wait()
	if !res.OK || res.Removed != 1 {
		t.Fatalf("run = %+v", res)
	}
	d := res.Details.(map[string]any)
	if d["transactions"].(int) < 12 || d["messages_deleted"].(int) != 1200 {
		t.Fatalf("details = %v", d)
	}
	if count(t, db, `SELECT COUNT(*) FROM messages WHERE session_key = 'web_big'`) != 0 ||
		count(t, db, `SELECT COUNT(*) FROM sessions WHERE key = 'web_big'`) != 0 {
		t.Fatal("big session not fully deleted")
	}
	// The bound that matters: a writer never waits as long as the 5 s
	// busy timeout (it would fail with SQLITE_BUSY), and writes go in
	// between the task's transactions. Under -race one transaction of 100
	// deletes with their FTS trigger work takes about a second; without
	// it, milliseconds.
	if txs := d["transactions"].(int); writes <= txs || maxWait > 4*time.Second {
		t.Fatalf("writer waited up to %v over %d writes (%d transactions)", maxWait, writes, txs)
	}
}

// A session that becomes active mid-run is left partially trimmed: its
// oldest messages are gone, the session and its newest messages stay.
func TestHumanRetention_PartialWhenActiveDuringRun(t *testing.T) {
	db, path := openGatewayDB(t)
	bigSession(t, db, "web_big", 300)
	env := HousekeepingEnv{Cfg: config.Default(), DBPath: path, DB: db}
	task := &HumanRetention{DB: db, Prefixes: map[string]int{"web_": 30}, Backup: env.retentionBackup,
		Now: func() time.Time { return testNow }, MessageBudget: 100, Yield: time.Millisecond}
	ctx := context.Background()
	hp, err := task.plan(ctx)
	if err != nil || len(hp.candidates) != 1 {
		t.Fatalf("plan %+v %v", hp, err)
	}
	budget, perTx, _ := task.budgets()
	prog := make([]humanProgress, 1)
	res, err := task.humanTx(ctx, hp.candidates, prog, 0, budget, perTx, sessionsTables(t, db))
	if err != nil || len(res.msgIDs[0]) != 100 {
		t.Fatalf("first tx %+v %v", res, err)
	}
	prog[0].deleted = 100
	addMessage(t, db, "web_big", "synthetic new", database.FormatStoredTime(testNow))
	res, err = task.humanTx(ctx, hp.candidates, prog, 0, budget, perTx, sessionsTables(t, db))
	if err != nil || len(res.stopped) != 1 || len(res.msgIDs) != 0 {
		t.Fatalf("second tx %+v %v", res, err)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM messages WHERE session_key = 'web_big'`); n != 201 {
		t.Fatalf("messages left %d, want 201", n)
	}
	// The oldest went first.
	if n := count(t, db, `SELECT COUNT(*) FROM messages WHERE id = 'web_big-00000' OR id = 'web_big-00099'`); n != 0 {
		t.Fatal("not oldest first")
	}
}

// A busy database: the task gives up within its timeout plus one busy
// timeout and deletes nothing.
func TestHumanRetention_BusyDatabaseDoesNotHang(t *testing.T) {
	f := newHumanFixture(t)
	ctx := context.Background()
	hp, err := f.task.plan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("sqlite", database.BuildDSN(f.path))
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
	tctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	start := time.Now()
	out, err := f.task.execute(tctx, hp.candidates)
	if elapsed := time.Since(start); elapsed > 9*time.Second {
		t.Fatalf("held for %v", elapsed)
	}
	if err == nil || len(out.deleted) != 0 {
		t.Fatalf("outcome %+v, %v", out, err)
	}
	if _, err := conn.ExecContext(ctx, `ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	if n := count(t, f.db, `SELECT COUNT(*) FROM sessions`); n != humanSessions {
		t.Fatalf("sessions = %d", n)
	}
}

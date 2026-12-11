package maintenance

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/database"
	"conduit/internal/housekeeping"
)

// humanFixture is a gateway.db with human sessions of every kind the task
// must tell apart, and a search.db mirror.
type humanFixture struct {
	db         *sql.DB
	searchPath string
	task       *HumanRetention
}

func newHumanFixture(t *testing.T) humanFixture {
	t.Helper()
	db, path := openGatewayDB(t)
	old, recent := daysAgo(40), daysAgo(10)
	for key, at := range map[string]string{
		"telegram_111_old":    database.FormatStoredTime(old),    // deleted
		"telegram_111_recent": database.FormatStoredTime(recent), // newer than 30 days
		"telegram_222_thread": database.FormatStoredTime(old),    // a thread's session
		"telegram_222_home":   database.FormatStoredTime(old),    // Main's home session
		"telegram_222_topic":  database.FormatStoredTime(old),    // a topic's session
		"telegram_333_busy":   database.FormatStoredTime(old),    // a turn in progress
		"telegram_444_bad":    "not a time",                      // unreadable
		"web_1_old":           database.FormatStoredTime(daysAgo(70)),
		"web_2_mid":           database.FormatStoredTime(daysAgo(50)),
		"tui_555_old":         database.FormatStoredTime(daysAgo(900)), // prefix not configured
		"cron_job_1":          database.FormatStoredTime(daysAgo(900)), // automated
		"topic_abc":           database.FormatStoredTime(daysAgo(900)),
	} {
		addSessionRaw(t, db, key, at)
	}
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

	return humanFixture{db: db, searchPath: searchPath, task: &HumanRetention{
		DB: db, Prefixes: map[string]int{"telegram_": 30, "web_": 60},
		SearchPath: searchPath, OpenSearch: OpenCareDB,
		Busy: func(key string) bool { return key == "telegram_333_busy" },
		Now:  func() time.Time { return testNow },
	}}
}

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
	// Off by default: a due run never picks it, even configured.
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
	if n := count(t, f.db, `SELECT COUNT(*) FROM sessions`); n != 13 {
		t.Fatalf("sessions = %d", n)
	}
}

func TestHumanRetention_PlanDryRunAndApply(t *testing.T) {
	f := newHumanFixture(t)
	ctx := context.Background()
	p := f.task.Plan(ctx)
	// Eligible: telegram_111_old (40 d > 30) and web_1_old (70 d > 60).
	// Kept past their age: thread, home, topic, busy, unreadable.
	if !p.Configured || p.Eligible != 2 || p.Kept != 5 || p.OldestAgeDays != 70 || p.Error != "" {
		t.Fatalf("plan = %+v", p)
	}
	for _, want := range []string{"thread 1", "home 1", "topic 1", "busy 1", "unreadable 1"} {
		if !strings.Contains(p.Detail, want) {
			t.Errorf("plan detail %q lacks %q", p.Detail, want)
		}
	}
	if res := f.task.Run(ctx, true); !res.OK || len(res.Deleted) != 0 || count(t, f.db, `SELECT COUNT(*) FROM sessions`) != 13 {
		t.Fatalf("dry run = %+v", res)
	}

	f.task.BatchSize = 1
	res := f.task.Run(ctx, false)
	if !res.OK || res.Removed != 2 || len(res.Warnings) != 0 {
		t.Fatalf("apply = %+v", res)
	}
	for _, key := range []string{"telegram_111_old", "web_1_old"} {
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
	if n := count(t, f.db, `SELECT COUNT(*) FROM sessions`); n != 11 {
		t.Fatalf("sessions left = %d, want 11", n)
	}
	// search.db mirror: the deleted session's rows only.
	sdb, err := OpenCareDB(f.searchPath)
	if err != nil {
		t.Fatal(err)
	}
	defer sdb.Close()
	if n := count(t, sdb, `SELECT COUNT(*) FROM messages_fts`); n != 1 {
		t.Fatalf("search rows left = %d, want 1", n)
	}
	// The audit: keyed references, never the key (it embeds a chat id).
	if len(res.Deleted) != 1 || len(res.Deleted[0].IDs) != 2 {
		t.Fatalf("deleted = %+v", res.Deleted)
	}
	for _, id := range res.Deleted[0].IDs {
		if !strings.HasPrefix(id, "session_") || strings.Contains(id, "telegram") || strings.Contains(id, "111") {
			t.Errorf("audit id %q", id)
		}
	}
	if strings.Contains(res.Summary, "telegram_111") {
		t.Errorf("summary names a session: %s", res.Summary)
	}
}

// A session that changes between the plan and its batch is skipped.
func TestHumanRetention_RecheckSkipsChanged(t *testing.T) {
	f := newHumanFixture(t)
	ctx := context.Background()
	hp, err := f.task.plan(ctx)
	if err != nil || len(hp.candidates) != 2 {
		t.Fatalf("plan = %+v, %v", hp, err)
	}
	addMessage(t, f.db, "telegram_111_old", "synthetic new", database.FormatStoredTime(testNow))
	// web_1_old joins a thread after the plan.
	mustExec(t, f.db, `INSERT INTO threads (id, principal, session_key, created_at, updated_at) VALUES ('t-2', 'owner', 'web_1_old', 'x', 'x')`)
	deleted, _, skipped, _, err := f.task.execute(ctx, hp.candidates)
	if err != nil || len(deleted) != 0 || skipped != 2 {
		t.Fatalf("deleted %v skipped %d err %v", deleted, skipped, err)
	}
	if n := count(t, f.db, `SELECT COUNT(*) FROM sessions`); n != 13 {
		t.Fatalf("sessions = %d", n)
	}
}

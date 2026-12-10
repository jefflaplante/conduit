package database

import "testing"

// Migration 23 creates the memo tables; a replay keeps rows; a memo id and
// (principal, session) are unique.
func TestMigration23_ThreadMemos(t *testing.T) {
	db := openDBAtVersion(t, 22)
	// Rows from before migration 23: an archived one and an open one.
	for _, q := range []string{
		`INSERT INTO threads (id, principal, session_key, archived_at, created_at, updated_at) VALUES ('t-old', 'owner', 'k-old', 'x', 'x', 'x')`,
		`INSERT INTO threads (id, principal, session_key, created_at, updated_at) VALUES ('t-open', 'owner', 'k-open', 'x', 'x')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	var by string
	if err := db.QueryRow(`SELECT COALESCE(archived_by, '') FROM threads WHERE id = 't-old'`).Scan(&by); err != nil || by != "system" {
		t.Fatalf("pre-existing archived row: archived_by %q %v, want system", by, err)
	}
	if err := db.QueryRow(`SELECT COALESCE(archived_by, '') FROM threads WHERE id = 't-open'`).Scan(&by); err != nil || by != "" {
		t.Fatalf("open row: archived_by %q %v, want none", by, err)
	}
	if _, err := db.Exec(`INSERT INTO thread_outbox (kind, principal, ref, created_at) VALUES ('purge', 'owner', 'k1', 'x')`); err != nil {
		t.Fatal(err)
	}
	ins := `INSERT INTO thread_memos (id, principal, thread_id, session_key, state, created_at, updated_at)
		VALUES (?, ?, 't-a', ?, 'ready', 'x', 'x')`
	if _, err := db.Exec(ins, "memo-1", "owner", "k1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ins, "memo-2", "owner", "k1"); err == nil {
		t.Fatal("two memos for one session")
	}
	if _, err := db.Exec(ins, "memo-3", "m_ana", "k1"); err != nil {
		t.Fatalf("another principal: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO thread_memo_spend (principal, day, usd) VALUES ('owner', '2026-01-01', 0.5)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO thread_due (principal, session_key, thread_id, archived_at, days, due_seen_at)
		VALUES ('owner', 'k1', 't-a', 'x', 90, 'x')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO thread_retention_meta (name, value) VALUES ('last_run_at', 'x')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM schema_migrations WHERE version >= 23`); err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatalf("replay: %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM thread_outbox`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("outbox rows after replay: %d %v", n, err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM thread_memos`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("rows after replay: %d %v", n, err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('threads') WHERE name = 'archived_by'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("archived_by column: %d %v", n, err)
	}
}

// A database already at 24 (housekeeping landed first) without a row for
// 23 gets 23 applied: versions above gaplessThrough run by their own row.
func TestMigration23_AppliedAfter24(t *testing.T) {
	db := openDBAtVersion(t, 22)
	for _, m := range GetMigrations() {
		if m.Version == 24 {
			if err := runMigration(db, m); err != nil {
				t.Fatal(err)
			}
		}
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'thread_memos'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("thread_memos before 23: %d %v", n, err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = 23`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("23 recorded: %d %v", n, err)
	}
	for _, table := range []string{"thread_memos", "thread_outbox", "thread_due", "thread_retention_meta", "housekeeping_runs"} {
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = ?`, table).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s after migrating: %d %v", table, n, err)
		}
	}
}

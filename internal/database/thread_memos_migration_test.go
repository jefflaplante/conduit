package database

import "testing"

// Migration 23 creates the memo tables; a replay keeps rows; a memo id and
// (principal, session) are unique.
func TestMigration23_ThreadMemos(t *testing.T) {
	db := openDBAtVersion(t, 22)
	if err := RunMigrations(db); err != nil {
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
	if err := db.QueryRow(`SELECT COUNT(*) FROM thread_memos`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("rows after replay: %d %v", n, err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('threads') WHERE name = 'archived_by'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("archived_by column: %d %v", n, err)
	}
}

package database

import "testing"

// Migration 26 adds the approvals of chains a tap may run. It is
// additive, runs by its own row, and can be replayed over a table that
// holds approvals.
func TestMigration26_TapChainApprovals(t *testing.T) {
	db := openDBAtVersion(t, 22)
	for _, m := range GetMigrations() {
		if m.Version >= 23 && m.Version <= 25 {
			if err := runMigration(db, m); err != nil {
				t.Fatal(err)
			}
		}
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'tap_chain_approvals'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("table before 26: %d %v", n, err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = 26`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("26 recorded: %d %v", n, err)
	}
	for _, col := range []string{"name", "sha256", "approved_at", "how"} {
		if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('tap_chain_approvals') WHERE name = ?`, col).Scan(&n); err != nil || n != 1 {
			t.Fatalf("column %s: %d %v", col, n, err)
		}
	}
	if _, err := db.Exec(`INSERT INTO tap_chain_approvals (name, sha256, approved_at, how) VALUES ('file-mail', 'abc', '2026-01-01T09:41:00Z', 'cli')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO tap_chain_approvals (name, sha256, approved_at, how) VALUES ('file-mail', 'def', '2026-01-01T09:41:00Z', 'cli')`); err == nil {
		t.Fatal("a second approval of the same name was stored")
	}
	for _, m := range GetMigrations() {
		if m.Version == 26 {
			if _, err := db.Exec(`DELETE FROM schema_migrations WHERE version = 26`); err != nil {
				t.Fatal(err)
			}
			if err := runMigration(db, m); err != nil {
				t.Fatalf("replay: %v", err)
			}
		}
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM tap_chain_approvals`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("approvals after replay: %d %v", n, err)
	}
}

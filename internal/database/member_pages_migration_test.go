package database

import (
	"context"
	"testing"
)

// Migration 36 adds a member's home layout and saved views. It is additive,
// runs by its own row and replays over tables that hold rows; a purge takes
// one member's rows and leaves the others'.
func TestMigration36_MemberPages(t *testing.T) {
	db := openDBAtVersion(t, 22)
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = 36`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("36 recorded: %d %v", n, err)
	}
	for _, pid := range []string{"m_alice", "m_bob"} {
		if _, err := db.Exec(`INSERT INTO surface_member_home (principal, layout, updated_at) VALUES (?, '{}', 'x')`, pid); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO surface_member_views (principal, name, kind, body) VALUES (?, 'week', 'canvas', '{}')`, pid); err != nil {
			t.Fatal(err)
		}
	}
	tx, _ := db.Begin()
	if err := addMemberPages(tx); err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit()
	if _, _, err := PurgePrincipalHome(context.Background(), db, "m_alice"); err != nil {
		t.Fatal(err)
	}
	for pid, want := range map[string]int{"m_alice": 0, "m_bob": 2} {
		if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM surface_member_home WHERE principal = ?) + (SELECT COUNT(*) FROM surface_member_views WHERE principal = ?)`, pid, pid).Scan(&n); err != nil || n != want {
			t.Fatalf("%s has %d rows, want %d (%v)", pid, n, want, err)
		}
	}
}

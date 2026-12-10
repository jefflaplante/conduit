package database

import "testing"

// Migration 22 creates the thread registry. A replay is a no-op and keeps
// rows; session_key is unique and (principal, id) is the key.
func TestMigration22_Threads(t *testing.T) {
	db := openDBAtVersion(t, 21)
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	if v, err := getCurrentVersion(db); err != nil || v < 22 {
		t.Fatalf("version = %d, %v", v, err)
	}
	ins := `INSERT INTO threads (id, principal, session_key, created_at, updated_at) VALUES (?, ?, ?, 'x', 'x')`
	if _, err := db.Exec(ins, "t-alpha", "owner", "tui_u1_1_u1_aaaa"); err != nil {
		t.Fatal(err)
	}
	// The same id under another principal is another thread.
	if _, err := db.Exec(ins, "t-alpha", "m_ana", "tui_principal:m_ana_2_x_bbbb"); err != nil {
		t.Fatalf("same id, other principal: %v", err)
	}
	if _, err := db.Exec(ins, "t-beta", "owner", "tui_u1_1_u1_aaaa"); err == nil {
		t.Fatal("a session mapped to two threads")
	}
	if _, err := db.Exec(ins, "t-alpha", "owner", "tui_u1_3_u1_cccc"); err == nil {
		t.Fatal("duplicate (principal, id)")
	}
	if _, err := db.Exec(`INSERT INTO threads_meta (principal, rev) VALUES ('owner', 7)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM schema_migrations WHERE version >= 22`); err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatalf("replay: %v", err)
	}
	var n, rev int
	if err := db.QueryRow(`SELECT COUNT(*) FROM threads`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("rows after replay: %d %v", n, err)
	}
	if err := db.QueryRow(`SELECT rev FROM threads_meta WHERE principal = 'owner'`).Scan(&rev); err != nil || rev != 7 {
		t.Fatalf("rev after replay: %d %v", rev, err)
	}
	var retention any
	if err := db.QueryRow(`SELECT retention_days FROM threads_meta WHERE principal = 'owner'`).Scan(&retention); err != nil || retention != nil {
		t.Fatalf("retention default = %v %v", retention, err)
	}
}

package database

import (
	"database/sql"
	"testing"
)

// Migration 30 adds a home tile's base size. It is additive, runs by its
// own row, keeps the tiles that are there and can be replayed.
func TestMigration30_HomeWidgetSize(t *testing.T) {
	db := openDBAtVersion(t, 22)
	for _, m := range GetMigrations() {
		if m.Version >= 23 && m.Version <= 29 {
			if err := runMigration(db, m); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := db.Exec(`INSERT INTO surface_home_widgets (id, title, root) VALUES ('acme', 'Acme', '{"type":"spacer"}')`); err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = 30`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("30 recorded: %d %v", n, err)
	}
	var size string
	if err := db.QueryRow(`SELECT size FROM surface_home_widgets WHERE id = 'acme'`).Scan(&size); err != nil || size != "" {
		t.Fatalf("an existing tile's size: %q %v", size, err)
	}
	if _, err := db.Exec(`UPDATE surface_home_widgets SET size = '{"width":"fixed"}' WHERE id = 'acme'`); err != nil {
		t.Fatal(err)
	}
	replay(t, db, 30)
	if err := db.QueryRow(`SELECT size FROM surface_home_widgets WHERE id = 'acme'`).Scan(&size); err != nil || size != `{"width":"fixed"}` {
		t.Fatalf("after replay: %q %v", size, err)
	}
}

// replay runs the migrations with these versions again, as if their rows
// had been lost.
func replay(t *testing.T, db *sql.DB, versions ...int) {
	t.Helper()
	for _, m := range GetMigrations() {
		for _, v := range versions {
			if m.Version != v {
				continue
			}
			if _, err := db.Exec(`DELETE FROM schema_migrations WHERE version = ?`, v); err != nil {
				t.Fatal(err)
			}
			if err := runMigration(db, m); err != nil {
				t.Fatalf("replay %d: %v", v, err)
			}
		}
	}
}

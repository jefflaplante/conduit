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

// Migration 31 adds a home page's base layout, like 30.
func TestMigration31_HomePageLayout(t *testing.T) {
	db := openDBAtVersion(t, 22)
	for _, m := range GetMigrations() {
		if m.Version >= 23 && m.Version <= 30 {
			if err := runMigration(db, m); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := db.Exec(`INSERT INTO surface_home_pages (id, name, pos) VALUES ('energy', 'Energy', 1)`); err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	var layout string
	if err := db.QueryRow(`SELECT layout FROM surface_home_pages WHERE id = 'energy'`).Scan(&layout); err != nil || layout != "" {
		t.Fatalf("an existing page's layout: %q %v", layout, err)
	}
	if _, err := db.Exec(`UPDATE surface_home_pages SET layout = '{"kind":"master"}' WHERE id = 'energy'`); err != nil {
		t.Fatal(err)
	}
	replay(t, db, 31)
	if err := db.QueryRow(`SELECT layout FROM surface_home_pages WHERE id = 'energy'`).Scan(&layout); err != nil || layout != `{"kind":"master"}` {
		t.Fatalf("after replay: %q %v", layout, err)
	}
}

// Migration 32 adds the rule table and a tile's overrides, like 30.
func TestMigration32_HomeRules(t *testing.T) {
	db := openDBAtVersion(t, 22)
	for _, m := range GetMigrations() {
		if m.Version >= 23 && m.Version <= 31 {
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
	var overrides string
	if err := db.QueryRow(`SELECT overrides FROM surface_home_widgets WHERE id = 'acme'`).Scan(&overrides); err != nil || overrides != "" {
		t.Fatalf("an existing tile's overrides: %q %v", overrides, err)
	}
	if _, err := db.Exec(`INSERT INTO home_rules (id, pos, match, "set", updated_at) VALUES ('r1', 0, '{"match":[{"id":"acme"}]}', '{"set":{"span":2}}', 'now')`); err != nil {
		t.Fatal(err)
	}
	replay(t, db, 32)
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM home_rules`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("after replay: %d %v", n, err)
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

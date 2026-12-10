package database

import (
	"database/sql"
	"testing"
)

// Migration 19 adds the page list table and a nullable page on home tiles.
// Tiles saved before it keep a NULL page (the first page), and replaying it
// is a no-op that keeps what was stored.
func TestMigration19_HomePages(t *testing.T) {
	db := openDBAtVersion(t, 18)
	if _, err := db.Exec(`INSERT INTO surface_home_widgets (id, root) VALUES ('old', '{"type":"divider"}')`); err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	if v, err := getCurrentVersion(db); err != nil || v < 19 {
		t.Fatalf("version = %d, %v; want at least 19", v, err)
	}
	if cols := topicsColumns(t, db, "surface_home_widgets"); !cols["page"] {
		t.Fatalf("page column missing: %v", cols)
	}
	if cols := topicsColumns(t, db, "surface_home_pages"); !cols["id"] || !cols["name"] || !cols["pos"] {
		t.Fatalf("surface_home_pages columns: %v", cols)
	}
	var page sql.NullString
	if err := db.QueryRow(`SELECT page FROM surface_home_widgets WHERE id = 'old'`).Scan(&page); err != nil || page.Valid {
		t.Fatalf("existing tile page = %+v, %v; want NULL", page, err)
	}
	var pages int
	if err := db.QueryRow(`SELECT COUNT(*) FROM surface_home_pages`).Scan(&pages); err != nil || pages != 0 {
		t.Fatalf("pages written by the migration: %d, %v", pages, err)
	}

	if _, err := db.Exec(`INSERT INTO surface_home_pages (id, name, pos) VALUES ('main', 'Home', 0), ('energy', 'Energy', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO surface_home_widgets (id, root, page) VALUES ('weather', 'null', 'energy')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM schema_migrations WHERE version >= 19`); err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatalf("replay migration 19: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM surface_home_pages`).Scan(&pages); err != nil || pages != 2 {
		t.Fatalf("pages after replay: %d, %v", pages, err)
	}
	if err := db.QueryRow(`SELECT page FROM surface_home_widgets WHERE id = 'weather'`).Scan(&page); err != nil || page.String != "energy" {
		t.Fatalf("tile page after replay = %+v, %v", page, err)
	}
}

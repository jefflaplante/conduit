package database

import (
	"database/sql"
	"testing"
)

// Migration 20 adds the saved views table and a nullable fields column on
// home tiles. Tiles saved before it keep NULL fields, and replaying it is a
// no-op that keeps what was stored.
func TestMigration20_SurfaceViews(t *testing.T) {
	db := openDBAtVersion(t, 19)
	if _, err := db.Exec(`INSERT INTO surface_home_widgets (id, root) VALUES ('old', '{"type":"divider"}')`); err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	if v, err := getCurrentVersion(db); err != nil || v < 20 {
		t.Fatalf("version = %d, %v; want at least 20", v, err)
	}
	if cols := topicsColumns(t, db, "surface_home_widgets"); !cols["fields"] {
		t.Fatalf("fields column missing: %v", cols)
	}
	cols := topicsColumns(t, db, "surface_views")
	for _, c := range []string{"name", "kind", "description", "body", "updated_at"} {
		if !cols[c] {
			t.Fatalf("surface_views lacks %s: %v", c, cols)
		}
	}
	var fields sql.NullString
	if err := db.QueryRow(`SELECT fields FROM surface_home_widgets WHERE id = 'old'`).Scan(&fields); err != nil || fields.Valid {
		t.Fatalf("existing tile fields = %+v, %v; want NULL", fields, err)
	}

	if _, err := db.Exec(`INSERT INTO surface_views (name, kind, body) VALUES ('energy', 'canvas', '{}')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE surface_home_widgets SET fields = '[{"id":"now","type":"metric"}]' WHERE id = 'old'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM schema_migrations WHERE version >= 20`); err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatalf("replay migration 20: %v", err)
	}
	var views int
	if err := db.QueryRow(`SELECT COUNT(*) FROM surface_views`).Scan(&views); err != nil || views != 1 {
		t.Fatalf("views after replay: %d, %v", views, err)
	}
	if err := db.QueryRow(`SELECT fields FROM surface_home_widgets WHERE id = 'old'`).Scan(&fields); err != nil || !fields.Valid {
		t.Fatalf("tile fields after replay = %+v, %v", fields, err)
	}
	if _, err := db.Exec(`INSERT INTO surface_views (name, kind, body) VALUES ('energy', 'tile', '{}')`); err == nil {
		t.Fatal("a second view with the same name was accepted")
	}
}

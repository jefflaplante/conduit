package database

import "testing"

// Migration 28 adds a plugin tile's header detail. It is additive, runs
// by its own row, keeps the tiles that are there and can be replayed.
func TestMigration28_HomeWidgetDetail(t *testing.T) {
	db := openDBAtVersion(t, 22)
	for _, m := range GetMigrations() {
		if m.Version >= 23 && m.Version <= 27 {
			if err := runMigration(db, m); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := db.Exec(`INSERT INTO surface_home_widgets (id, title, root) VALUES ('plugin.acme.now', 'Now', '{"type":"spacer"}')`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('surface_home_widgets') WHERE name = 'detail'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("column before 28: %d %v", n, err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = 28`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("28 recorded: %d %v", n, err)
	}
	var detail string
	if err := db.QueryRow(`SELECT detail FROM surface_home_widgets WHERE id = 'plugin.acme.now'`).Scan(&detail); err != nil || detail != "" {
		t.Fatalf("an existing tile's detail: %q %v", detail, err)
	}
	if _, err := db.Exec(`UPDATE surface_home_widgets SET detail = '2 rooms' WHERE id = 'plugin.acme.now'`); err != nil {
		t.Fatal(err)
	}
	for _, m := range GetMigrations() {
		if m.Version == 28 {
			if _, err := db.Exec(`DELETE FROM schema_migrations WHERE version = 28`); err != nil {
				t.Fatal(err)
			}
			if err := runMigration(db, m); err != nil {
				t.Fatalf("replay: %v", err)
			}
		}
	}
	if err := db.QueryRow(`SELECT detail FROM surface_home_widgets WHERE id = 'plugin.acme.now'`).Scan(&detail); err != nil || detail != "2 rooms" {
		t.Fatalf("detail after replay: %q %v", detail, err)
	}
}

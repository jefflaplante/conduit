package database

import (
	"testing"
	"time"
)

// Migration 25 adds the queue of row actions. It is additive, runs by its
// own row (a database already past it by another version still gets it),
// and can be replayed over a table that holds entries.
func TestMigration25_SurfaceItemActions(t *testing.T) {
	db := openDBAtVersion(t, 22)
	for _, m := range GetMigrations() {
		if m.Version == 23 || m.Version == 24 {
			if err := runMigration(db, m); err != nil {
				t.Fatal(err)
			}
		}
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'surface_item_actions'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("table before 25: %d %v", n, err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = 25`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("25 recorded: %d %v", n, err)
	}
	for _, col := range []string{"op_id", "widget_id", "node_id", "item_id", "action", "ref", "tier", "urgency", "effect", "flags",
		"binding", "state", "settled", "attempts", "enqueued_at", "not_before", "due_at", "claimed_at", "lease_until",
		"finished_at", "error", "client"} {
		if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('surface_item_actions') WHERE name = ?`, col).Scan(&n); err != nil || n != 1 {
			t.Fatalf("column %s: %d %v", col, n, err)
		}
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_surface_item_actions_queue'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("queue index: %d %v", n, err)
	}
	now := FormatStoredTime(time.Date(2026, 1, 1, 9, 41, 0, 0, time.UTC))
	if _, err := db.Exec(`INSERT INTO surface_item_actions (op_id, widget_id, node_id, item_id, action, tier, state, enqueued_at, not_before)
		VALUES ('op-1', 'inbox', 'inbox', 'm1', 'archive', 'local', 'queued', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO surface_item_actions (op_id, widget_id, node_id, item_id, action, tier, state, enqueued_at, not_before)
		VALUES ('op-1', 'inbox', 'inbox', 'm2', 'archive', 'local', 'queued', ?, ?)`, now, now); err == nil {
		t.Fatal("a second entry with the same op id was stored")
	}
	// Replay: the migration again over a table with an entry in it.
	for _, m := range GetMigrations() {
		if m.Version == 25 {
			if _, err := db.Exec(`DELETE FROM schema_migrations WHERE version = 25`); err != nil {
				t.Fatal(err)
			}
			if err := runMigration(db, m); err != nil {
				t.Fatalf("replay: %v", err)
			}
		}
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM surface_item_actions`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("entries after replay: %d %v", n, err)
	}
}

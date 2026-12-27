package database

import "testing"

// Migration 34 adds focus_timers and push_activity_tokens. It is additive,
// runs by its own row and replays over tables that hold rows.
func TestMigration34_Focus(t *testing.T) {
	db := openDBAtVersion(t, 22)
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = 34`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("34 recorded: %d %v", n, err)
	}
	for _, q := range []string{
		`INSERT INTO focus_timers (principal, rev, state, acted_at, updated_at) VALUES ('owner', 1, '{}', 1, 1)`,
		`INSERT INTO push_activity_tokens (principal, device_id, kind, topic, environment, token, updated_at)
			VALUES ('owner', 'dev', 'start', 'com.example.aegis.ios', 'sandbox', 'ab', 'x')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	tx, _ := db.Begin()
	if err := addFocus(tx); err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit()
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM focus_timers) + (SELECT COUNT(*) FROM push_activity_tokens)`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("replay lost rows: %d %v", n, err)
	}
}

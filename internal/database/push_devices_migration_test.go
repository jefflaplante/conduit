package database

import "testing"

// Migration 33 adds push_devices. It is additive, runs by its own row and
// replays over a table that holds rows.
func TestMigration33_PushDevices(t *testing.T) {
	db := openDBAtVersion(t, 22)
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = 33`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("33 recorded: %d %v", n, err)
	}
	if _, err := db.Exec(`INSERT INTO push_devices (id, principal, device_id, platform, topic, environment, token, created_at, updated_at)
		VALUES ('pd_1', 'owner', 'dev', 'ios', 'com.example.aegis.ios', 'sandbox', 'ab', 'x', 'x')`); err != nil {
		t.Fatal(err)
	}
	tx, _ := db.Begin()
	if err := addPushDevices(tx); err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit()
	if err := db.QueryRow(`SELECT COUNT(*) FROM push_devices`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("replay lost rows: %d %v", n, err)
	}
}

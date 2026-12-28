package database

import "testing"

// Migration 35 adds camera_detections and camera_watch. It is additive,
// runs by its own row and replays over tables that hold rows.
func TestMigration35_CameraDetections(t *testing.T) {
	db := openDBAtVersion(t, 22)
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = 35`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("35 recorded: %d %v", n, err)
	}
	if _, err := db.Exec(`INSERT INTO camera_detections (event_id, camera, kinds, started_at, updated_at) VALUES ('ev', 'cam-1', 1, 5, 5);
		INSERT INTO camera_watch (from_at, to_at) VALUES (1, 9)`); err != nil {
		t.Fatal(err)
	}
	tx, _ := db.Begin()
	if err := addCameraDetections(tx); err != nil {
		t.Fatal(err)
	}
	_ = tx.Commit()
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM camera_detections) + (SELECT COUNT(*) FROM camera_watch)`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("replay lost rows: %d %v", n, err)
	}
}

package database

import "database/sql"

// addCameraDetections is migration 35: what the cameras recognized and when
// the gateway was listening for it (internal/camera/detections,
// docs/rich-client.md "Detections"). Times are Unix milliseconds.
//
// Additive and replay-safe (CREATE ... IF NOT EXISTS). An older binary
// ignores the tables; rollback = drop them.
func addCameraDetections(tx *sql.Tx) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS camera_detections (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			event_id    TEXT NOT NULL UNIQUE,
			camera      TEXT NOT NULL,
			kinds       INTEGER NOT NULL,
			started_at  INTEGER NOT NULL,
			ended_at    INTEGER NOT NULL DEFAULT 0,
			end_known   INTEGER NOT NULL DEFAULT 0,
			still_bytes INTEGER NOT NULL DEFAULT 0,
			updated_at  INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_camera_detections_time ON camera_detections(started_at, id)`,
		`CREATE INDEX IF NOT EXISTS idx_camera_detections_open ON camera_detections(id) WHERE ended_at = 0`,
		`CREATE INDEX IF NOT EXISTS idx_camera_detections_still ON camera_detections(id) WHERE still_bytes > 0`,
		`CREATE TABLE IF NOT EXISTS camera_watch (
			id      INTEGER PRIMARY KEY AUTOINCREMENT,
			from_at INTEGER NOT NULL,
			to_at   INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_camera_watch_to ON camera_watch(to_at)`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

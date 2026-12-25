package database

import "database/sql"

// addPushDevices is migration 33: the devices that registered for Apple
// push notifications (internal/push, docs/push.md). One row per app
// install (device_id) and principal; a token belongs to one row only.
//
// Additive and replay-safe (CREATE ... IF NOT EXISTS). An older binary
// ignores the table; rollback = drop it.
func addPushDevices(tx *sql.Tx) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS push_devices (
			id            TEXT PRIMARY KEY,
			principal     TEXT NOT NULL,
			auth_token_id TEXT NOT NULL DEFAULT '',
			device_id     TEXT NOT NULL,
			platform      TEXT NOT NULL,
			topic         TEXT NOT NULL,
			environment   TEXT NOT NULL,
			token         TEXT NOT NULL,
			client        TEXT NOT NULL DEFAULT '',
			device_name   TEXT NOT NULL DEFAULT '',
			app_version   TEXT NOT NULL DEFAULT '',
			kinds         TEXT,
			created_at    TEXT NOT NULL,
			updated_at    TEXT NOT NULL,
			last_push_at  TEXT,
			last_status   TEXT,
			fail_count    INTEGER NOT NULL DEFAULT 0,
			UNIQUE (principal, device_id, topic),
			UNIQUE (environment, topic, token)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_push_devices_principal ON push_devices(principal)`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

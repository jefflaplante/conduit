package database

import "database/sql"

// addFocus is migration 34: the shared focus timer (internal/focus), one
// row per person, and the tokens its iPhone Live Activity is started and
// updated with (internal/push), beside push_devices.
//
// Additive and replay-safe (CREATE ... IF NOT EXISTS). An older binary
// ignores the tables; rollback = drop them.
func addFocus(tx *sql.Tx) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS focus_timers (
			principal   TEXT PRIMARY KEY,
			rev         INTEGER NOT NULL,
			state       TEXT NOT NULL,
			acted_at    INTEGER NOT NULL,
			by_device   TEXT NOT NULL DEFAULT '',
			op_id       TEXT NOT NULL DEFAULT '',
			alerted_end INTEGER NOT NULL DEFAULT 0,
			updated_at  INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS push_activity_tokens (
			principal     TEXT NOT NULL,
			device_id     TEXT NOT NULL,
			kind          TEXT NOT NULL,
			auth_token_id TEXT NOT NULL DEFAULT '',
			topic         TEXT NOT NULL,
			environment   TEXT NOT NULL,
			token         TEXT NOT NULL,
			activity_id   TEXT NOT NULL DEFAULT '',
			started_at    TEXT,
			updated_at    TEXT NOT NULL,
			PRIMARY KEY (principal, device_id, kind)
		)`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

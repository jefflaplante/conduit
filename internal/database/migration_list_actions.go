package database

import "database/sql"

// addSurfaceItemActions is migration 25: the queue of actions the user ran
// on the rows of a home tile's list (gateway/list_actions_store.go). One
// row per action, keyed by the op id the client minted, so a resend is
// recognised. Times are text in StoredTimeLayout.
//
//	tier     who handles it: local (the gateway applies the effect)
//	effect   remove, keep or set, as the action had it when it was run
//	flags    for set: the row flags it writes, as JSON
//	binding  the handler's fixed arguments as JSON (empty for local)
//	state    queued, claimed, done, failed or cancelled
//	settled  1 once the entry no longer changes how its row is shown
//
// Additive and replay-safe (CREATE ... IF NOT EXISTS). An older binary
// ignores the table; rollback = drop it.
func addSurfaceItemActions(tx *sql.Tx) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS surface_item_actions (
			op_id       TEXT PRIMARY KEY,
			widget_id   TEXT NOT NULL,
			node_id     TEXT NOT NULL,
			item_id     TEXT NOT NULL,
			action      TEXT NOT NULL,
			ref         TEXT NOT NULL DEFAULT '',
			tier        TEXT NOT NULL,
			urgency     TEXT NOT NULL DEFAULT '',
			effect      TEXT NOT NULL DEFAULT '',
			flags       TEXT NOT NULL DEFAULT '',
			binding     TEXT NOT NULL DEFAULT '',
			state       TEXT NOT NULL,
			settled     INTEGER NOT NULL DEFAULT 0,
			attempts    INTEGER NOT NULL DEFAULT 0,
			enqueued_at TEXT NOT NULL,
			not_before  TEXT NOT NULL,
			due_at      TEXT,
			claimed_at  TEXT,
			lease_until TEXT,
			finished_at TEXT,
			error       TEXT NOT NULL DEFAULT '',
			client      TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_surface_item_actions_queue
			ON surface_item_actions (widget_id, state, enqueued_at)`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

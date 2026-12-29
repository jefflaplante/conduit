package database

import "database/sql"

// addMemberPages is migration 36: how a household member's home screen is
// arranged (surface_member_home, one row per member: pages and places as
// JSON, surface.MemberLayout) and their saved views (surface_member_views,
// the member's counterpart of surface_views).
//
// Additive and replay-safe (CREATE ... IF NOT EXISTS). An older binary
// ignores the tables; rollback = drop them.
func addMemberPages(tx *sql.Tx) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS surface_member_home (
			principal  TEXT PRIMARY KEY,
			layout     TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS surface_member_views (
			principal   TEXT NOT NULL,
			name        TEXT NOT NULL,
			kind        TEXT NOT NULL,
			description TEXT NOT NULL DEFAULT '',
			body        TEXT NOT NULL,
			updated_at  TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (principal, name)
		)`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

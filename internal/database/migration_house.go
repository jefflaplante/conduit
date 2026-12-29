package database

import "database/sql"

// addHousePlacements is migration 37: where the home devices are in the
// owner's house plans (internal/house). The plans themselves are files.
// Migration 36 belongs to work in flight on another branch.
//
// Additive and replay-safe. An older binary ignores the tables; rollback =
// drop them.
func addHousePlacements(tx *sql.Tx) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS house_placements (
			house      TEXT NOT NULL,
			entity     TEXT NOT NULL,
			floor      TEXT NOT NULL,
			x          REAL NOT NULL,
			y          REAL NOT NULL,
			z          REAL NOT NULL,
			room       TEXT NOT NULL DEFAULT '',
			dx         REAL,
			dy         REAL,
			label      TEXT NOT NULL DEFAULT '',
			updated_at INTEGER NOT NULL,
			PRIMARY KEY (house, entity)
		)`,
		`CREATE TABLE IF NOT EXISTS house_revs (
			house TEXT PRIMARY KEY,
			rev   INTEGER NOT NULL
		)`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

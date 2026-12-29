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

// addHousePlacementShows is migration 38: what a placed device is drawn as
// ("light", "switch", or "" for not said). Replay-safe; an older binary
// never reads the column.
func addHousePlacementShows(tx *sql.Tx) error {
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('house_placements') WHERE name = 'shows'`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := tx.Exec(`ALTER TABLE house_placements ADD COLUMN shows TEXT NOT NULL DEFAULT ''`)
	return err
}

// addHousePlacementOutside is migration 39: how far a device outside the
// house is from its room, in metres; NULL for one inside. Replay-safe; an
// older binary never reads or writes the columns.
func addHousePlacementOutside(tx *sql.Tx) error {
	for _, column := range []string{"ox", "oy"} {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('house_placements') WHERE name = ?`, column).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			continue
		}
		if _, err := tx.Exec(`ALTER TABLE house_placements ADD COLUMN ` + column + ` REAL`); err != nil {
			return err
		}
	}
	return nil
}

// addHousePlacementCamera is migration 40: the camera chosen for a placed
// door ("camera:<id>", "none", or "" for none chosen). Replay-safe; an older
// binary never reads or writes the column.
func addHousePlacementCamera(tx *sql.Tx) error {
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('house_placements') WHERE name = 'camera'`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := tx.Exec(`ALTER TABLE house_placements ADD COLUMN camera TEXT NOT NULL DEFAULT ''`)
	return err
}

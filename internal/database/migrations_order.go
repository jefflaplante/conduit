package database

import (
	"database/sql"

	"conduit/internal/housekeeping"
)

// Migration 24 and the rule that decides which migrations still have to
// run (moved from migrations.go).

// addHousekeeping is migration 24.
func addHousekeeping(tx *sql.Tx) error {
	for _, stmt := range housekeeping.SchemaStatements() {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// gaplessThrough is the last version up to which migrations were always
// added in order. Up to it a version at or below the highest applied one
// counts as applied (as before; some old databases may not have a row for
// every version). Above it each version counts as applied only when its own
// row exists, so a migration that lands after a higher-numbered one (a
// reserved number) still runs.
const gaplessThrough = 22

// migrationPending reports whether version v still has to run, given the
// highest applied version and the applied set (see gaplessThrough).
func migrationPending(v, current int, applied map[int]bool) bool {
	if applied[v] {
		return false
	}
	return v > gaplessThrough || v > current
}

// appliedVersions returns the versions schema_migrations records.
func appliedVersions(db *sql.DB) (map[int]bool, error) {
	rows, err := db.Query(`SELECT version FROM schema_migrations`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int]bool{}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out[v] = true
	}
	return out, rows.Err()
}

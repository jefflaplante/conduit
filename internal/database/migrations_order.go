package database

import (
	"database/sql"

	"strings"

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

// settingsSchemaSQL is the runtime settings schema (internal/settings).
const settingsSchemaSQL = `
CREATE TABLE IF NOT EXISTS settings (
	key        TEXT PRIMARY KEY,
	value      TEXT NOT NULL DEFAULT '',
	deleted    INTEGER NOT NULL DEFAULT 0,
	rev        INTEGER NOT NULL,
	updated_at TEXT NOT NULL,
	updated_by TEXT NOT NULL DEFAULT '',
	source     TEXT NOT NULL DEFAULT '',
	seal       TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS settings_history (
	id        INTEGER PRIMARY KEY AUTOINCREMENT,
	key       TEXT NOT NULL,
	action    TEXT NOT NULL,
	old_value TEXT NOT NULL DEFAULT '',
	new_value TEXT NOT NULL DEFAULT '',
	rev       INTEGER NOT NULL,
	at        TEXT NOT NULL,
	by        TEXT NOT NULL DEFAULT '',
	source    TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS settings_meta (
	id  INTEGER PRIMARY KEY CHECK (id = 1),
	rev INTEGER NOT NULL
)`

// SettingsSchemaStatements returns the statements that create the runtime
// settings tables. They live here, not in internal/settings, because that
// package imports the config package, which imports this one.
func SettingsSchemaStatements() []string {
	var out []string
	for _, stmt := range strings.Split(settingsSchemaSQL, ";") {
		if s := strings.TrimSpace(stmt); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// addSettings is migration 27 (25 and 26 are taken by work on other
// branches; above gaplessThrough a version runs by its own row, so the
// order they land in does not matter).
func addSettings(tx *sql.Tx) error {
	for _, stmt := range SettingsSchemaStatements() {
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

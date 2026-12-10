package database

import "database/sql"

// Rich-client surface migrations 19-21 (moved from migrations.go).

// addMemberHome is migration 21.
func addMemberHome(tx *sql.Tx) error {
	for _, col := range []struct{ name, def string }{
		{"principal", "TEXT NOT NULL DEFAULT 'owner'"},
		{"shared", "INTEGER NOT NULL DEFAULT 0"},
	} {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('surface_home_widgets') WHERE name = ?`, col.name).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			continue
		}
		if _, err := tx.Exec(`ALTER TABLE surface_home_widgets ADD COLUMN ` + col.name + ` ` + col.def); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_surface_home_widgets_principal ON surface_home_widgets(principal)`); err != nil {
		return err
	}
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS media_owner (
		id         TEXT NOT NULL,
		principal  TEXT NOT NULL,
		created_at TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (id, principal)
	)`)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`CREATE INDEX IF NOT EXISTS idx_media_owner_principal ON media_owner(principal)`)
	return err
}

// addSurfaceViews is migration 20.
func addSurfaceViews(tx *sql.Tx) error {
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS surface_views (
		name        TEXT PRIMARY KEY,
		kind        TEXT NOT NULL,
		description TEXT NOT NULL DEFAULT '',
		body        TEXT NOT NULL,
		updated_at  TEXT NOT NULL DEFAULT ''
	)`); err != nil {
		return err
	}
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('surface_home_widgets') WHERE name = 'fields'`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := tx.Exec(`ALTER TABLE surface_home_widgets ADD COLUMN fields TEXT`)
	return err
}

// addHomePages is migration 19.
func addHomePages(tx *sql.Tx) error {
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS surface_home_pages (
		id   TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		pos  INTEGER NOT NULL
	)`); err != nil {
		return err
	}
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('surface_home_widgets') WHERE name = 'page'`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := tx.Exec(`ALTER TABLE surface_home_widgets ADD COLUMN page TEXT`)
	return err
}

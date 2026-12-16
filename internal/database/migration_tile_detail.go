package database

import "database/sql"

// addHomeWidgetDetail is migration 28: surface_home_widgets.detail, the
// short line at the right of the header of a tile the gateway draws from a
// plugin's view (surface.Widget.Detail). ” for every other tile.
//
// Additive and replay-safe (the column is added only when missing). An
// older binary ignores it, and its home save writes rows without it, so
// after a rollback a plugin tile's detail is empty until the newer binary
// draws the tile again.
func addHomeWidgetDetail(tx *sql.Tx) error {
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('surface_home_widgets') WHERE name = 'detail'`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := tx.Exec(`ALTER TABLE surface_home_widgets ADD COLUMN detail TEXT NOT NULL DEFAULT ''`)
	return err
}

// addHomeWidgetColumn is migration 29: surface_home_widgets.col, the
// column of a wide page a plugin's tile stacks in (surface.Widget.Column),
// 0 for none. Additive and replay-safe, and to an older binary as
// addHomeWidgetDetail's column is.
func addHomeWidgetColumn(tx *sql.Tx) error {
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('surface_home_widgets') WHERE name = 'col'`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := tx.Exec(`ALTER TABLE surface_home_widgets ADD COLUMN col INTEGER NOT NULL DEFAULT 0`)
	return err
}

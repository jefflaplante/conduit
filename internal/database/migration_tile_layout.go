package database

import "database/sql"

// Tile layout (docs/rich-client.md, "Tile sizes, page layouts and
// rules"). Each migration here is additive, replay-safe (a column is added
// only when missing) and applied by its own schema_migrations row.

// addColumnIfMissing adds column to table with the given definition
// unless the table has it already.
func addColumnIfMissing(tx *sql.Tx, table, column, definition string) error {
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := tx.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column + ` ` + definition)
	return err
}

// addHomeWidgetSize is migration 30: surface_home_widgets.size, a home
// tile's base size limits as JSON ({"width":"fixed","max_width":480,
// "max_height":520,"compact":"hide"}; surface.TileSize), ” for none.
// An older binary ignores it, and its home save writes rows without it,
// so after a rollback every tile is drawn without limits until the agent
// or the plugin sets them again.
func addHomeWidgetSize(tx *sql.Tx) error {
	return addColumnIfMissing(tx, "surface_home_widgets", "size", `TEXT NOT NULL DEFAULT ''`)
}

// addHomePageLayout is migration 31: surface_home_pages.layout, a home
// page's base layout as JSON ({"kind":"master","side":"leading",
// "ratio":0.6,"hero":""} or {"kind":"columns","widths":[0.5,0.25,0.25]};
// surface.PageLayout), ” for the grid. An older binary ignores it, and
// its page save writes rows without it, so after a rollback every page is
// a grid until the agent or a plugin entry sets its layout again.
func addHomePageLayout(tx *sql.Tx) error {
	return addColumnIfMissing(tx, "surface_home_pages", "layout", `TEXT NOT NULL DEFAULT ''`)
}

package database

import "database/sql"

// addTapChainApprovals is migration 26: the chains the owner approved a
// tap on a list row to run (internal/tapchain). One row per chain name,
// bound to the SHA-256 of the chain's canonical content, so a chain file
// that changes afterwards no longer matches.
//
//	how  prompt (answered in the owner's conversation) or cli
//
// Additive and replay-safe (CREATE ... IF NOT EXISTS). An older binary
// ignores the table; rollback = drop it.
func addTapChainApprovals(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS tap_chain_approvals (
		name        TEXT PRIMARY KEY,
		sha256      TEXT NOT NULL,
		approved_at TEXT NOT NULL,
		how         TEXT NOT NULL
	)`)
	return err
}

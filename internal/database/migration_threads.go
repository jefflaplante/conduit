package database

import (
	"database/sql"
	"log"
)

// addThreads is migration 22: the thread registry (internal/threads).
//
// threads: one row per thread, keyed by (principal, id) so an id of another
// principal is simply not found. session_key is unique: a session belongs to
// at most one thread, which is what makes concurrent creates and adopts from
// two devices converge. archived_at NULL = open. home_session_key is set
// only on Main (id "main"): the chat's home session, where /home returns.
// Times use StoredTimeLayout.
//
// threads_meta: per principal, the list revision (bumped in the same
// transaction as every change, so it survives a restart) and the archive
// retention the principal chose (NULL = the configured default).
//
// idx_messages_session_ts (session_key, timestamp) serves paged history in
// display order (internal/threads). Building it reads every message once:
// roughly a second per few hundred thousand messages; the size is logged.
func addThreads(tx *sql.Tx) error {
	var exists, n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_messages_session_ts'`).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		if err := tx.QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&n); err != nil {
			return err
		}
		log.Printf("migration 22: building index idx_messages_session_ts over %d messages", n)
		if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_messages_session_ts ON messages(session_key, timestamp)`); err != nil {
			return err
		}
	}
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS threads (
			id                 TEXT NOT NULL,
			principal          TEXT NOT NULL,
			session_key        TEXT NOT NULL,
			home_session_key   TEXT NOT NULL DEFAULT '',
			main               INTEGER NOT NULL DEFAULT 0,
			title              TEXT NOT NULL DEFAULT '',
			title_auto         INTEGER NOT NULL DEFAULT 1,
			position           INTEGER NOT NULL DEFAULT 0,
			archived_at        TEXT,
			keep               INTEGER NOT NULL DEFAULT 0,
			stop_on_disconnect INTEGER NOT NULL DEFAULT 0,
			grace_seconds      INTEGER NOT NULL DEFAULT 0,
			epoch              INTEGER NOT NULL DEFAULT 0,
			created_at         TEXT NOT NULL,
			updated_at         TEXT NOT NULL,
			PRIMARY KEY (principal, id)
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_threads_session_key ON threads(session_key)`,
		`CREATE INDEX IF NOT EXISTS idx_threads_principal_archived ON threads(principal, archived_at)`,
		`CREATE TABLE IF NOT EXISTS threads_meta (
			principal      TEXT PRIMARY KEY,
			rev            INTEGER NOT NULL DEFAULT 0,
			retention_days INTEGER,
			updated_at     TEXT NOT NULL DEFAULT ''
		)`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return nil
}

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

// addThreadMemos is migration 23: thread memos and retention bookkeeping
// (internal/threads memo*.go, retention_due.go). A memo row is keyed by
// an id derived from (principal, session key), so a memo never moves to
// another thread; (principal, session_key) is unique. state is waiting (no
// usable memo: reason, attempts, next_attempt_at), in_progress (partial
// notes in progress), ready or deleted (the thread is gone, the memo
// stays). The coverage tuple
// (epoch, cov_messages, last_rowid, cov_chars, archived_at) says which
// state of the thread the memo or its progress is of.
// thread_due records when each archived thread was first seen past its
// retention (two-phase deletion), thread_retention_meta the trusted
// clock and the deletion mode, thread_memo_spend the owner's memo spend
// per UTC day, thread_outbox the work a deletion leaves to do after its
// transaction (search purge, Brain copy, audit line), kept until done;
// threads gains archived_by. Times use StoredTimeLayout.
func addThreadMemos(tx *sql.Tx) error {
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS thread_memos (
			id                TEXT PRIMARY KEY,
			principal         TEXT NOT NULL,
			thread_id         TEXT NOT NULL,
			session_key       TEXT NOT NULL,
			title             TEXT NOT NULL DEFAULT '',
			thread_created_at TEXT,
			archived_at       TEXT,
			deleted_at        TEXT,
			message_count     INTEGER NOT NULL DEFAULT 0,
			epoch             INTEGER NOT NULL DEFAULT 0,
			cov_messages      INTEGER NOT NULL DEFAULT 0,
			last_rowid        INTEGER NOT NULL DEFAULT 0,
			cov_chars         INTEGER NOT NULL DEFAULT 0,
			kind              TEXT NOT NULL DEFAULT '',
			coverage          TEXT NOT NULL DEFAULT 'none',
			chunks_read       INTEGER NOT NULL DEFAULT 0,
			chars_read        INTEGER NOT NULL DEFAULT 0,
			total_chars       INTEGER NOT NULL DEFAULT 0,
			progress          TEXT NOT NULL DEFAULT '',
			summary           TEXT NOT NULL DEFAULT '',
			notes             TEXT NOT NULL DEFAULT '',
			media_ids         TEXT NOT NULL DEFAULT '',
			model             TEXT NOT NULL DEFAULT '',
			cost_usd          REAL NOT NULL DEFAULT 0,
			state             TEXT NOT NULL,
			reason            TEXT NOT NULL DEFAULT '',
			attempts          INTEGER NOT NULL DEFAULT 0,
			next_attempt_at   TEXT,
			brain_key         TEXT NOT NULL DEFAULT '',
			ready_at          TEXT,
			created_at        TEXT NOT NULL,
			updated_at        TEXT NOT NULL
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_thread_memos_session ON thread_memos(principal, session_key)`,
		`CREATE INDEX IF NOT EXISTS idx_thread_memos_updated ON thread_memos(principal, updated_at)`,
		`CREATE TABLE IF NOT EXISTS thread_memo_spend (
			principal TEXT NOT NULL,
			day       TEXT NOT NULL,
			usd       REAL NOT NULL DEFAULT 0,
			PRIMARY KEY (principal, day)
		)`,
		`CREATE TABLE IF NOT EXISTS thread_due (
			principal   TEXT NOT NULL,
			session_key TEXT NOT NULL,
			thread_id   TEXT NOT NULL,
			archived_at TEXT NOT NULL,
			days        INTEGER NOT NULL,
			due_seen_at TEXT NOT NULL,
			PRIMARY KEY (principal, session_key)
		)`,
		`CREATE TABLE IF NOT EXISTS thread_outbox (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			kind       TEXT NOT NULL,
			principal  TEXT NOT NULL,
			ref        TEXT NOT NULL DEFAULT '',
			payload    TEXT NOT NULL DEFAULT '',
			attempts   INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS thread_retention_meta (
			name  TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	// threads.archived_by: who archived a thread, "user" or "system" (the
	// upgrade's overflow homes, anything the gateway archives itself).
	// Only a user's archive is ever subject to retention. Rows archived
	// before this migration are "system": nothing proves a user did it.
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('threads') WHERE name = 'archived_by'`).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		if _, err := tx.Exec(`ALTER TABLE threads ADD COLUMN archived_by TEXT`); err != nil {
			return err
		}
	}
	_, err := tx.Exec(`UPDATE threads SET archived_by = 'system' WHERE archived_at IS NOT NULL AND archived_by IS NULL`)
	return err
}

package database

import (
	"database/sql"
	"fmt"
	"log"
	"net/url"
	"strings"

	_ "modernc.org/sqlite"
)

// Migration represents a database migration. SQL runs first, then Func
// (for data migrations that need Go, e.g. parsing timestamps); both run in
// the migration's transaction, which also records the version.
type Migration struct {
	Version int
	Name    string
	SQL     string
	Func    func(tx *sql.Tx) error
}

// GetMigrations returns all available migrations in order
func GetMigrations() []Migration {
	return []Migration{
		{
			Version: 1,
			Name:    "create_sessions_table",
			SQL: `
				CREATE TABLE IF NOT EXISTS sessions (
					key TEXT PRIMARY KEY,
					user_id TEXT NOT NULL,
					channel_id TEXT NOT NULL,
					created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
					updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
					message_count INTEGER DEFAULT 0,
					context TEXT DEFAULT '{}'
				);
				
				CREATE TABLE IF NOT EXISTS messages (
					id TEXT PRIMARY KEY,
					session_key TEXT NOT NULL,
					role TEXT NOT NULL,
					content TEXT NOT NULL,
					timestamp DATETIME DEFAULT CURRENT_TIMESTAMP,
					metadata TEXT DEFAULT '{}',
					FOREIGN KEY (session_key) REFERENCES sessions (key)
				);
				
				CREATE INDEX IF NOT EXISTS idx_sessions_user_channel ON sessions (user_id, channel_id);
				CREATE INDEX IF NOT EXISTS idx_sessions_updated_at ON sessions (updated_at);
				CREATE INDEX IF NOT EXISTS idx_messages_session_key ON messages (session_key);
				CREATE INDEX IF NOT EXISTS idx_messages_timestamp ON messages (timestamp);
			`,
		},
		{
			Version: 2,
			Name:    "create_auth_tokens_table",
			SQL: `
				-- Create auth_tokens table for API authentication
				CREATE TABLE IF NOT EXISTS auth_tokens (
					token_id TEXT PRIMARY KEY,
					client_name TEXT NOT NULL,
					hashed_token TEXT NOT NULL UNIQUE,
					created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
					expires_at DATETIME,
					last_used_at DATETIME,
					is_active BOOLEAN DEFAULT 1,
					metadata TEXT DEFAULT '{}'
				);
				
				-- Create indexes for performance
				CREATE INDEX IF NOT EXISTS idx_auth_tokens_client_name ON auth_tokens (client_name);
				CREATE INDEX IF NOT EXISTS idx_auth_tokens_expires_at ON auth_tokens (expires_at);
				CREATE INDEX IF NOT EXISTS idx_auth_tokens_hashed_token ON auth_tokens (hashed_token);
				CREATE INDEX IF NOT EXISTS idx_auth_tokens_active ON auth_tokens (is_active);
				
				-- Create a migration tracking table
				CREATE TABLE IF NOT EXISTS schema_migrations (
					version INTEGER PRIMARY KEY,
					name TEXT NOT NULL,
					applied_at DATETIME DEFAULT CURRENT_TIMESTAMP
				);
			`,
		},
		{
			Version: 3,
			Name:    "create_telegram_pairings_table",
			SQL: `
				-- Create telegram_pairings table for Telegram pairing system
				CREATE TABLE IF NOT EXISTS telegram_pairings (
					code VARCHAR(36) PRIMARY KEY,
					user_id TEXT NOT NULL,
					created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
					expires_at TIMESTAMP NOT NULL,
					is_active BOOLEAN DEFAULT 1,
					metadata TEXT DEFAULT '{}'
				);

				-- Create indexes for performance
				CREATE INDEX IF NOT EXISTS idx_telegram_pairings_user_id ON telegram_pairings (user_id);
				CREATE INDEX IF NOT EXISTS idx_telegram_pairings_expires_at ON telegram_pairings (expires_at);
				CREATE INDEX IF NOT EXISTS idx_telegram_pairings_is_active ON telegram_pairings (is_active);
			`,
		},
		{
			Version: 4,
			Name:    "create_fts5_search_tables",
			SQL: `
				-- Chunk storage for workspace markdown files
				CREATE TABLE IF NOT EXISTS document_chunks (
					id INTEGER PRIMARY KEY AUTOINCREMENT,
					file_path TEXT NOT NULL,
					heading TEXT NOT NULL DEFAULT '',
					chunk_index INTEGER NOT NULL,
					content TEXT NOT NULL,
					file_hash TEXT NOT NULL,
					updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
				);

				CREATE INDEX IF NOT EXISTS idx_chunks_file_path ON document_chunks(file_path);
				CREATE INDEX IF NOT EXISTS idx_chunks_file_hash ON document_chunks(file_hash);

				-- FTS5 index over document chunks
				CREATE VIRTUAL TABLE IF NOT EXISTS document_chunks_fts USING fts5(
					content,
					heading,
					content=document_chunks,
					content_rowid=id,
					tokenize='porter unicode61'
				);

				-- Triggers to keep FTS5 in sync with document_chunks
				CREATE TRIGGER IF NOT EXISTS chunks_ai AFTER INSERT ON document_chunks BEGIN
					INSERT INTO document_chunks_fts(rowid, content, heading)
					VALUES (new.id, new.content, new.heading);
				END;

				CREATE TRIGGER IF NOT EXISTS chunks_ad AFTER DELETE ON document_chunks BEGIN
					INSERT INTO document_chunks_fts(document_chunks_fts, rowid, content, heading)
					VALUES ('delete', old.id, old.content, old.heading);
				END;

				CREATE TRIGGER IF NOT EXISTS chunks_au AFTER UPDATE ON document_chunks BEGIN
					INSERT INTO document_chunks_fts(document_chunks_fts, rowid, content, heading)
					VALUES ('delete', old.id, old.content, old.heading);
					INSERT INTO document_chunks_fts(rowid, content, heading)
					VALUES (new.id, new.content, new.heading);
				END;

				-- Standalone FTS5 index for session messages (standalone because messages uses TEXT PK)
				CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
					message_id,
					session_key,
					role,
					content,
					tokenize='porter unicode61'
				);

				-- Backfill existing messages into FTS5
				INSERT INTO messages_fts(message_id, session_key, role, content)
				SELECT id, session_key, role, content FROM messages;
			`,
		},
		{
			Version: 5,
			Name:    "add_messages_fts_sync_triggers",
			SQL: `
				-- Triggers to keep messages_fts in sync with messages table.
				-- Migration 4 created messages_fts but only did initial backfill.
				-- These triggers ensure FTS stays in sync for new/updated/deleted messages.

				-- Trigger for INSERT: add new message to FTS index
				CREATE TRIGGER IF NOT EXISTS messages_fts_insert AFTER INSERT ON messages BEGIN
					INSERT INTO messages_fts(message_id, session_key, role, content)
					VALUES (new.id, new.session_key, new.role, new.content);
				END;

				-- Trigger for DELETE: remove message from FTS index
				CREATE TRIGGER IF NOT EXISTS messages_fts_delete AFTER DELETE ON messages BEGIN
					DELETE FROM messages_fts WHERE message_id = old.id;
				END;

				-- Trigger for UPDATE: update message in FTS index
				CREATE TRIGGER IF NOT EXISTS messages_fts_update AFTER UPDATE ON messages BEGIN
					DELETE FROM messages_fts WHERE message_id = old.id;
					INSERT INTO messages_fts(message_id, session_key, role, content)
					VALUES (new.id, new.session_key, new.role, new.content);
				END;
			`,
		},
		{
			Version: 6,
			Name:    "add_token_hash_version",
			SQL: `
				-- Add hash_version column to auth_tokens.
				-- Existing tokens are plain SHA256 (version 1).
				-- New tokens use HMAC-SHA256 (version 2).
				ALTER TABLE auth_tokens ADD COLUMN hash_version INTEGER NOT NULL DEFAULT 1;
			`,
		},
		{
			Version: 7,
			Name:    "create_ingest_dlq_table",
			SQL: `
				-- Dead-letter queue for ingress messages dropped under backpressure
				-- (msgSemaphore full). Provides an audit trail for otherwise-silent drops.
				CREATE TABLE IF NOT EXISTS ingest_dlq (
					id INTEGER PRIMARY KEY AUTOINCREMENT,
					channel_id TEXT NOT NULL,
					user_id TEXT NOT NULL DEFAULT '',
					session_key TEXT NOT NULL DEFAULT '',
					text TEXT NOT NULL DEFAULT '',
					reason TEXT NOT NULL,
					dropped_at DATETIME DEFAULT CURRENT_TIMESTAMP
				);

				CREATE INDEX IF NOT EXISTS idx_ingest_dlq_dropped_at ON ingest_dlq (dropped_at);
				CREATE INDEX IF NOT EXISTS idx_ingest_dlq_channel_id ON ingest_dlq (channel_id);
			`,
		},
		{
			Version: 8,
			Name:    "create_alert_history_table",
			SQL: `
				-- Historical record of alerts fired and actions taken.
				-- Needed for SRE compliance and post-mortems (conduit-2uvp).
				-- Write path: heartbeat delivery registry records every attempted
				-- delivery (success or failure). Query path is intentionally
				-- minimal (ListRecent); follow-up tickets may add filtering,
				-- retention, CLI / HTTP surfaces.
				CREATE TABLE IF NOT EXISTS alert_history (
					id INTEGER PRIMARY KEY AUTOINCREMENT,
					fired_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
					alert_type TEXT NOT NULL,
					severity TEXT NOT NULL,
					source TEXT,
					message TEXT NOT NULL,
					details TEXT,
					action_taken TEXT,
					action_result TEXT
				);

				-- "Recent alerts" queries use fired_at DESC.
				CREATE INDEX IF NOT EXISTS idx_alert_history_fired_at ON alert_history (fired_at DESC);
				-- Filter queries by type / severity.
				CREATE INDEX IF NOT EXISTS idx_alert_history_alert_type ON alert_history (alert_type);
				CREATE INDEX IF NOT EXISTS idx_alert_history_severity ON alert_history (severity);
			`,
		},
		{
			Version: 9,
			Name:    "messages_fts_indexed_delete_triggers",
			SQL:     messagesFTSIndexedTriggersSQL,
		},
		{
			// conduit-a636: data only; see migration_timestamps.go.
			Version: 10,
			Name:    "normalize_message_session_timestamps",
			Func:    normalizeTimestampsMigration,
		},
		{
			// conduit-43vk: topic switcher. A chat's pointer selects a
			// topic, and each topic owns its own session. Home is not a
			// row: a missing or empty pointer is the chat's default session.
			Version: 11,
			Name:    "create_topics_tables",
			SQL: `
				CREATE TABLE IF NOT EXISTS topics (
					id          INTEGER PRIMARY KEY AUTOINCREMENT,
					slug        TEXT NOT NULL UNIQUE,
					name        TEXT NOT NULL,
					status      TEXT NOT NULL DEFAULT 'active',
					persona     TEXT DEFAULT '',
					summary     TEXT DEFAULT '',
					session_key TEXT NOT NULL,
					created_at  DATETIME DEFAULT CURRENT_TIMESTAMP,
					updated_at  DATETIME DEFAULT CURRENT_TIMESTAMP
				);
				CREATE INDEX IF NOT EXISTS idx_topics_session ON topics(session_key);

				CREATE TABLE IF NOT EXISTS topic_pointers (
					chat_id    TEXT PRIMARY KEY,
					topic_slug TEXT DEFAULT ''
				);
			`,
		},
		{
			// conduit-331g: a topic's prompt profile (JSON skill allowlist
			// and context-file skip list). NULL = the full prompt.
			Version: 12,
			Name:    "add_topics_prompt_profile",
			Func:    addTopicsPromptProfile,
		},
		{
			// C1: explicit telegram_pairings.status (pending, approved,
			// superseded); is_active=0 no longer means "approved".
			Version: 13,
			Name:    "add_telegram_pairings_status",
			Func:    addTelegramPairingsStatus,
		},
		{
			// H1: the chat a topic is scoped to, set only for topics a
			// restricted caller (non-owner client, non-interactive turn)
			// created; such callers see and change only their own topics.
			// NULL = an owner topic, shared across the owner's chats.
			Version: 14,
			Name:    "add_topics_owner",
			Func:    addTopicsOwner,
		},
		{
			// The rich-client home screen: tiles that belong to the gateway
			// rather than to a session, so they survive restarts. One row
			// per tile; root is the tile's scene as JSON. refresh_* is the
			// tile's refresh schedule ('' = none); the job itself lives in
			// the scheduler and is re-created from these rows on start.
			Version: 15,
			Name:    "create_surface_home_widgets",
			SQL: `
				CREATE TABLE IF NOT EXISTS surface_home_widgets (
					id                   TEXT PRIMARY KEY,
					title                TEXT NOT NULL DEFAULT '',
					ord                  INTEGER NOT NULL DEFAULT 0,
					hidden               INTEGER NOT NULL DEFAULT 0,
					refresh_every        TEXT NOT NULL DEFAULT '',
					refresh_instructions TEXT NOT NULL DEFAULT '',
					updated_at           TEXT NOT NULL DEFAULT '',
					root                 TEXT NOT NULL
				);
			`,
		},
		{
			// A home tile's width in columns of the client's home grid
			// (0 = the client's default). Checks the column first, so a
			// replay is a no-op.
			Version: 16,
			Name:    "add_surface_home_widgets_span",
			Func:    addHomeWidgetSpan,
		},
		{
			// A session's surface (its canvas and pinned widgets) as one
			// JSON snapshot, so it survives a gateway restart. updated_at
			// is in the canonical stored layout; rows that have not
			// changed for a month are pruned at start.
			Version: 17,
			Name:    "create_surface_sessions",
			SQL: `
				CREATE TABLE IF NOT EXISTS surface_sessions (
					session_key TEXT PRIMARY KEY,
					snapshot    TEXT NOT NULL,
					updated_at  TEXT NOT NULL DEFAULT ''
				);
				CREATE INDEX IF NOT EXISTS idx_surface_sessions_updated_at ON surface_sessions(updated_at);
			`,
		},
		{
			// A home tile the user closed in a client while it has a
			// refresh schedule: kept, not shown, until its next change.
			// Checks the column first, so a replay is a no-op.
			Version: 18,
			Name:    "add_surface_home_widgets_dismissed",
			Func:    addHomeWidgetDismissed,
		},
		{
			// Home pages: the ordered page list (no rows = the one default
			// page, nothing is written until the list changes) and each
			// tile's page (NULL = the first page). A tile row whose root is
			// "null" is a placement-only entry for a client's built-in tile.
			// Replay-safe: the table is created if missing and the column
			// is checked first.
			Version: 19,
			Name:    "add_surface_home_pages",
			Func:    addHomePages,
		},
		{
			// Saved views: one row per view (name unique across kinds; body
			// is the whole view as JSON, scenes included) and nullable
			// surface_home_widgets.fields (JSON list of a tile's data
			// fields; NULL = none). Replay-safe: the table is created if
			// missing and the column is checked first.
			Version: 20,
			Name:    "add_surface_views",
			Func:    addSurfaceViews,
		},
		{
			// Household members' home screens and media (multi-user phase
			// 4): surface_home_widgets.principal (every existing row, and
			// every row written without it, is the owner's) and .shared
			// (an owner tile shared with members), and media_owner (who
			// may fetch a stored image; an image with no row is the
			// owner's). Additive and replay-safe: columns are checked
			// first, the table is created if missing. Inert without
			// members: nothing writes a member row or a media_owner row.
			Version: 21,
			Name:    "add_member_home_and_media_owner",
			Func:    addMemberHome,
		},
		{
			// Thread sync for rich clients (docs/rich-client.md,
			// "Threads"): threads (one row per thread of a principal,
			// mapped to one session; unique session_key) and threads_meta
			// (per-principal list revision and retention choice).
			// Additive and replay-safe (CREATE ... IF NOT EXISTS). Inert
			// until a client declares threads.v1: nothing writes a row
			// before that.
			Version: 22,
			Name:    "create_threads",
			Func:    addThreads,
		},
		{
			// Thread memos (owner decision 8): thread_memos keeps the memo
			// of an archived thread, written and committed before
			// retention deletes the thread, and kept after it;
			// thread_memo_spend, thread_due, thread_outbox,
			// thread_retention_meta and threads.archived_by. Additive and
			// replay-safe; applied by its own schema_migrations row, also
			// on a database already at 24.
			Version: 23,
			Name:    "create_thread_memos",
			Func:    addThreadMemos,
		},
		{
			// Housekeeping run history and lease (docs/housekeeping.md):
			// housekeeping_runs and housekeeping_lease. Additive and
			// replay-safe (CREATE ... IF NOT EXISTS); the housekeeping
			// package also creates them on first use for a database opened
			// without migrating. An older binary ignores them; rollback =
			// drop the two tables.
			Version: 24,
			Name:    "create_housekeeping",
			Func:    addHousekeeping,
		},
		{
			// The queue of row actions on home tile lists
			// (migration_list_actions.go): surface_item_actions. Additive
			// and replay-safe; applied by its own schema_migrations row.
			Version: 25,
			Name:    "create_surface_item_actions",
			Func:    addSurfaceItemActions,
		},
		{
			// The chains the owner approved a tap to run, each bound to
			// its content hash (migration_tap_chains.go):
			// tap_chain_approvals. Additive and replay-safe; applied by
			// its own schema_migrations row.
			Version: 26,
			Name:    "create_tap_chain_approvals",
			Func:    addTapChainApprovals,
		},
		{
			// Runtime settings (internal/settings): settings (config keys
			// that overlay config.json, sealed rows), settings_history and
			// settings_meta. Additive and replay-safe (CREATE ... IF NOT
			// EXISTS). An older binary ignores them and runs on the config
			// file alone; rollback = drop the three tables.
			Version: 27,
			Name:    "create_settings",
			Func:    addSettings,
		},
		{
			// A plugin tile's header detail (migration_tile_detail.go):
			// surface_home_widgets.detail. Additive and replay-safe;
			// applied by its own schema_migrations row.
			Version: 28,
			Name:    "add_surface_home_widgets_detail",
			Func:    addHomeWidgetDetail,
		},
		{
			// A plugin tile's column hint (migration_tile_detail.go):
			// surface_home_widgets.col. Additive and replay-safe;
			// applied by its own schema_migrations row.
			Version: 29,
			Name:    "add_surface_home_widgets_col",
			Func:    addHomeWidgetColumn,
		},
		{
			// A home tile's base size limits (migration_tile_layout.go):
			// surface_home_widgets.size. Additive and replay-safe; applied
			// by its own schema_migrations row.
			Version: 30,
			Name:    "add_surface_home_widgets_size",
			Func:    addHomeWidgetSize,
		},
		{
			// A home page's base layout (migration_tile_layout.go):
			// surface_home_pages.layout. Additive and replay-safe;
			// applied by its own schema_migrations row.
			Version: 31,
			Name:    "add_surface_home_pages_layout",
			Func:    addHomePageLayout,
		},
		{
			// Home rules and the user's own tile placement
			// (migration_tile_layout.go): home_rules and
			// surface_home_widgets.overrides. Additive and replay-safe;
			// applied by its own schema_migrations row.
			Version: 32,
			Name:    "create_home_rules",
			Func:    addHomeRules,
		},
		{
			// Apple push notification devices (internal/push). Additive
			// and replay-safe; applied by its own schema_migrations row.
			Version: 33,
			Name:    "create_push_devices",
			Func:    addPushDevices,
		},
		{
			// The shared focus timer (internal/focus) and its Live
			// Activity's push tokens. Additive and replay-safe; applied by
			// its own schema_migrations row.
			Version: 34,
			Name:    "create_focus",
			Func:    addFocus,
		},
		{
			// What the cameras recognized (internal/camera/detections).
			// Additive and replay-safe; applied by its own
			// schema_migrations row.
			Version: 35,
			Name:    "create_camera_detections",
			Func:    addCameraDetections,
		},
		{
			// Members' home pages and saved views
			// (surface/home_member_pages.go, views_member.go). Additive and
			// replay-safe; applied by its own schema_migrations row.
			Version: 36,
			Name:    "create_member_pages",
			Func:    addMemberPages,
		},
		{
			// Where the home devices are in the owner's house plans
			// (internal/house). Additive and replay-safe;
			// applied by its own schema_migrations row.
			Version: 37,
			Name:    "create_house_placements",
			Func:    addHousePlacements,
		},
		{
			// What a placed device is drawn as. Additive and replay-safe;
			// applied by its own schema_migrations row.
			Version: 38,
			Name:    "add_house_placement_shows",
			Func:    addHousePlacementShows,
		},
		{
			// How far outside the house a placed device is. Additive and
			// replay-safe; applied by its own schema_migrations row.
			Version: 39,
			Name:    "add_house_placement_outside",
			Func:    addHousePlacementOutside,
		},
		{
			// Whose picture is shown while a placed door is asked about.
			// Additive and replay-safe; applied by its own
			// schema_migrations row.
			Version: 40,
			Name:    "add_house_placement_camera",
			Func:    addHousePlacementCamera,
		},
	}
}

// addHomeWidgetDismissed is migration 18.
func addHomeWidgetDismissed(tx *sql.Tx) error {
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('surface_home_widgets') WHERE name = 'dismissed'`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := tx.Exec(`ALTER TABLE surface_home_widgets ADD COLUMN dismissed INTEGER NOT NULL DEFAULT 0`)
	return err
}

// addHomeWidgetSpan is migration 16.
func addHomeWidgetSpan(tx *sql.Tx) error {
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('surface_home_widgets') WHERE name = 'span'`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := tx.Exec(`ALTER TABLE surface_home_widgets ADD COLUMN span INTEGER NOT NULL DEFAULT 0`)
	return err
}

// addTopicsOwner is migration 14. Like migration 12 it checks each column
// first, so replaying it is a no-op.
func addTopicsOwner(tx *sql.Tx) error {
	for _, col := range []string{"owner_channel", "owner_user"} {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('topics') WHERE name = ?`, col).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			continue
		}
		if _, err := tx.Exec(`ALTER TABLE topics ADD COLUMN ` + col + ` TEXT`); err != nil {
			return err
		}
	}
	return nil
}

// addTopicsPromptProfile is migration 12. SQLite has no ADD COLUMN IF NOT
// EXISTS, so the column is checked first: replaying the migration (as an
// upgrade test that rewinds schema_migrations does) is a no-op.
func addTopicsPromptProfile(tx *sql.Tx) error {
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('topics') WHERE name = 'prompt_profile'`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := tx.Exec(`ALTER TABLE topics ADD COLUMN prompt_profile TEXT`)
	return err
}

// messagesFTSIndexedTriggersSQL is migration 9 (conduit-3dad). The delete
// and update triggers from migration 5 remove a message's FTS row with
// "WHERE message_id = old.id", which FTS5 answers by scanning the whole
// table: every deleted message cost a full scan (about 80 ms per delete
// at 50k messages). FTS5 cannot index a column, but message_id is itself a
// full-text column, so a phrase MATCH on it finds the row through the FTS
// index; the "message_id = old.id" term then filters out rows that only
// share the tokens. The same string tokenizes the same way in the
// document and in the query, so the phrase always matches the row.
//
// An id with no ASCII letter or digit may tokenize to nothing (and a
// phrase with no tokens matches nothing), so those ids, and NULL, keep
// the old full-scan statement: each operation is split into two triggers
// whose WHEN clauses are exact complements, so exactly one fires.
//
// Triggers only; no data changes. Idempotent (DROP ... IF EXISTS).
const messagesFTSIndexedTriggersSQL = `
	DROP TRIGGER IF EXISTS messages_fts_delete;
	DROP TRIGGER IF EXISTS messages_fts_delete_scan;
	DROP TRIGGER IF EXISTS messages_fts_update;
	DROP TRIGGER IF EXISTS messages_fts_update_scan;

	CREATE TRIGGER messages_fts_delete AFTER DELETE ON messages
	WHEN coalesce(old.id GLOB '*[A-Za-z0-9]*', 0) BEGIN
		DELETE FROM messages_fts
		WHERE message_id MATCH '"' || replace(old.id, '"', '""') || '"'
		  AND message_id = old.id;
	END;

	CREATE TRIGGER messages_fts_delete_scan AFTER DELETE ON messages
	WHEN NOT coalesce(old.id GLOB '*[A-Za-z0-9]*', 0) BEGIN
		DELETE FROM messages_fts WHERE message_id = old.id;
	END;

	CREATE TRIGGER messages_fts_update AFTER UPDATE ON messages
	WHEN coalesce(old.id GLOB '*[A-Za-z0-9]*', 0) BEGIN
		DELETE FROM messages_fts
		WHERE message_id MATCH '"' || replace(old.id, '"', '""') || '"'
		  AND message_id = old.id;
		INSERT INTO messages_fts(message_id, session_key, role, content)
		VALUES (new.id, new.session_key, new.role, new.content);
	END;

	CREATE TRIGGER messages_fts_update_scan AFTER UPDATE ON messages
	WHEN NOT coalesce(old.id GLOB '*[A-Za-z0-9]*', 0) BEGIN
		DELETE FROM messages_fts WHERE message_id = old.id;
		INSERT INTO messages_fts(message_id, session_key, role, content)
		VALUES (new.id, new.session_key, new.role, new.content);
	END;
`

// RunMigrations executes all pending migrations
func RunMigrations(db *sql.DB) error {
	// First, create the migrations table if it doesn't exist
	if err := ensureMigrationsTable(db); err != nil {
		return fmt.Errorf("failed to create migrations table: %w", err)
	}

	// Get current schema version
	currentVersion, err := getCurrentVersion(db)
	if err != nil {
		return fmt.Errorf("failed to get current version: %w", err)
	}

	applied, err := appliedVersions(db)
	if err != nil {
		return fmt.Errorf("failed to read applied migrations: %w", err)
	}

	// Run pending migrations
	migrations := GetMigrations()
	for _, migration := range migrations {
		if !migrationPending(migration.Version, currentVersion, applied) {
			continue // Already applied
		}

		if err := runMigration(db, migration); err != nil {
			return fmt.Errorf("failed to run migration %d (%s): %w", migration.Version, migration.Name, err)
		}
	}

	return nil
}

// ensureMigrationsTable creates the schema_migrations table if it doesn't exist
func ensureMigrationsTable(db *sql.DB) error {
	sql := `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			applied_at DATETIME DEFAULT CURRENT_TIMESTAMP
		);
	`
	_, err := db.Exec(sql)
	return err
}

// getCurrentVersion returns the current schema version
func getCurrentVersion(db *sql.DB) (int, error) {
	var version int
	err := db.QueryRow("SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&version)
	if err != nil {
		// If table doesn't exist, return version 0
		if err.Error() == "SQL logic error: no such table: schema_migrations (1)" {
			return 0, nil
		}
		return 0, err
	}
	return version, nil
}

// runMigration executes a single migration
func runMigration(db *sql.DB, migration Migration) error {
	// Start transaction
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Execute migration SQL, then the migration's Go function
	if strings.TrimSpace(migration.SQL) != "" {
		if _, err := tx.Exec(migration.SQL); err != nil {
			return err
		}
	}
	if migration.Func != nil {
		if err := migration.Func(tx); err != nil {
			return err
		}
	}

	// Record migration as applied
	if _, err := tx.Exec(
		"INSERT INTO schema_migrations (version, name) VALUES (?, ?)",
		migration.Version, migration.Name,
	); err != nil {
		return err
	}

	// Commit transaction
	return tx.Commit()
}

// BuildDSN constructs a SQLite DSN with PRAGMAs embedded so every pool
// connection gets them automatically. The modernc.org/sqlite driver applies
// _pragma parameters on each new connection and sorts busy_timeout first.
func BuildDSN(path string) string {
	return dsnFor(path, url.Values{
		"_pragma": []string{
			"busy_timeout=5000",
			"journal_mode=WAL",
			"synchronous=NORMAL",
			"cache_size=10000",
			"foreign_keys=1",
			"wal_autocheckpoint=1000",
		},
		"_txlock": []string{"immediate"},
	})
}

// dsnFor is the one place a database path becomes a DSN: "file:" + the
// path as given + the query. BuildDSN and CreateIncremental both use it,
// so they name the same file.
func dsnFor(path string, query url.Values) string {
	return "file:" + path + "?" + query.Encode()
}

// ConfigureDatabase sets pool limits, verifies PRAGMAs, and runs migrations.
// PRAGMAs are now applied via BuildDSN — this function no longer issues them.
func ConfigureDatabase(db *sql.DB) error {
	// Configure connection pool for SQLite
	// SQLite serializes writes, so limit connections to avoid contention.
	// WAL mode allows concurrent readers, so we allow a few connections.
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(0) // Don't expire connections

	// Verify PRAGMAs were applied (they come from the DSN now)
	var busyTimeout int
	if err := db.QueryRow("PRAGMA busy_timeout").Scan(&busyTimeout); err == nil {
		if busyTimeout != 5000 {
			log.Printf("WARNING: busy_timeout is %d, expected 5000 — DSN PRAGMAs may not be applied", busyTimeout)
		}
	}

	// Run all pending migrations
	if err := RunMigrations(db); err != nil {
		return fmt.Errorf("failed to run migrations: %w", err)
	}

	return nil
}

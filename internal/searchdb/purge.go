package searchdb

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"conduit/internal/database"
)

// PurgeSessionMessages removes every mirrored message of the given
// sessions from search.db's messages_fts in one transaction (multi-user
// phase 2: `conduit member remove --purge`). A search.db without
// messages_fts is left alone. Returns the rows removed.
func PurgeSessionMessages(ctx context.Context, db *sql.DB, keys []string) (int, error) {
	if db == nil || len(keys) == 0 {
		return 0, nil
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE name = 'messages_fts'`).Scan(&n); err != nil {
		return 0, fmt.Errorf("check messages_fts: %w", err)
	}
	if n == 0 {
		return 0, nil
	}
	const batch = 200
	total := 0
	err := database.RetryOnBusy(5, func() error {
		total = 0
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback() //nolint:errcheck // no-op after Commit
		for i := 0; i < len(keys); i += batch {
			part := keys[i:min(i+batch, len(keys))]
			args := make([]any, len(part))
			for j, k := range part {
				args[j] = k
			}
			res, err := tx.ExecContext(ctx, `DELETE FROM messages_fts WHERE session_key IN (?`+strings.Repeat(",?", len(part)-1)+`)`, args...)
			if err != nil {
				return err
			}
			if c, err := res.RowsAffected(); err == nil {
				total += int(c)
			}
		}
		return tx.Commit()
	})
	if err != nil {
		return 0, fmt.Errorf("purge search index: %w", err)
	}
	return total, nil
}

// SessionKeys returns every session key with message rows in search.db
// (for orphan sweeps: rows whose session no longer exists in gateway.db).
func SessionKeys(ctx context.Context, db *sql.DB) ([]string, error) {
	if db == nil {
		return nil, nil
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE name = 'messages_fts'`).Scan(&n); err != nil || n == 0 {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT session_key FROM messages_fts`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// PurgeOrphanMessages removes search.db message rows whose session no
// longer exists in gateway.db (gatewayDB): a purge that never ran or was
// lost. Returns how many sessions' rows went.
func PurgeOrphanMessages(ctx context.Context, gatewayDB, db *sql.DB) (int, error) {
	if gatewayDB == nil || db == nil {
		return 0, nil
	}
	keys, err := SessionKeys(ctx, db)
	if err != nil || len(keys) == 0 {
		return 0, err
	}
	var gone []string
	for _, k := range keys {
		var n int
		if err := gatewayDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE key = ?`, k).Scan(&n); err != nil {
			return 0, err
		}
		if n == 0 {
			gone = append(gone, k)
		}
	}
	if len(gone) == 0 {
		return 0, nil
	}
	if _, err := PurgeSessionMessages(ctx, db, gone); err != nil {
		return 0, err
	}
	return len(gone), nil
}

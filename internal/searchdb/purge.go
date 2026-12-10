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

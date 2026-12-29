package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Media ownership and member home rows (migration 21, multi-user phase 4).
//
// media_owner records which principals may fetch a stored image. A stored
// image with no row is the owner's (it was stored before the household had
// members, or by the owner then), so the gateway writes rows only once the
// install has members, and a member who stores bytes that already existed
// without a row also records the owner, so purging the member can never
// delete the owner's picture.

// MediaOwnerOwner is the principal recorded for the owner's (and the
// system's) images.
const MediaOwnerOwner = "owner"

// RecordMediaOwner records that principal may fetch media id. existed says
// the file was already stored before this import: if it then has no owner
// row, it is the owner's, and that is recorded first.
func RecordMediaOwner(ctx context.Context, db *sql.DB, id, principal string, existed bool) error {
	if db == nil {
		return errors.New("the gateway database is not open")
	}
	if id == "" || principal == "" {
		return errors.New("media owner: empty id or principal")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := FormatStoredTime(time.Now())
	if existed && principal != MediaOwnerOwner {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM media_owner WHERE id = ?`, id).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO media_owner (id, principal, created_at) VALUES (?, ?, ?)`, id, MediaOwnerOwner, now); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO media_owner (id, principal, created_at) VALUES (?, ?, ?)`, id, principal, now); err != nil {
		return err
	}
	return tx.Commit()
}

// MediaOwnedBy reports whether principal is recorded for media id.
func MediaOwnedBy(ctx context.Context, db *sql.DB, id, principal string) (bool, error) {
	if db == nil {
		return false, errors.New("the gateway database is not open")
	}
	var n int
	err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM media_owner WHERE id = ? AND principal = ?`, id, principal).Scan(&n)
	return n > 0, err
}

// MediaOwnedWithPrefix lists principal's media ids that start with prefix,
// at most two (one is an answer, two are ambiguous).
func MediaOwnedWithPrefix(ctx context.Context, db *sql.DB, principal, prefix string) ([]string, error) {
	return queryStrings(ctx, db, `SELECT id FROM media_owner WHERE principal = ? AND substr(id, 1, length(?)) = ? LIMIT 2`, principal, prefix, prefix)
}

// MediaStoredSince counts the images recorded for principal since then.
func MediaStoredSince(ctx context.Context, db *sql.DB, principal string, since time.Time) (int, error) {
	if db == nil {
		return 0, errors.New("the gateway database is not open")
	}
	var n int
	err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM media_owner WHERE principal = ? AND created_at >= ?`, principal, FormatStoredTime(since)).Scan(&n)
	return n, err
}

// MediaOwnerIDs lists every media id with an owner row.
func MediaOwnerIDs(ctx context.Context, db *sql.DB) ([]string, error) {
	return queryStrings(ctx, db, `SELECT DISTINCT id FROM media_owner ORDER BY id`)
}

// DeleteMediaOwnerRows forgets every owner row of the given ids (their
// files were pruned).
func DeleteMediaOwnerRows(ctx context.Context, db *sql.DB, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `DELETE FROM media_owner WHERE id = ?`, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// MediaOnlyOwnedBy lists the media ids whose only owner row is
// principal's and that no saved home tile or view of another principal, no saved
// session surface and no message still shows. Call it after the principal's sessions
// (and so their surfaces) are deleted: what is left is safe to delete.
func MediaOnlyOwnedBy(ctx context.Context, db *sql.DB, principal string) ([]string, error) {
	ids, err := queryStrings(ctx, db, `SELECT id FROM media_owner WHERE principal = ?
		AND id NOT IN (SELECT id FROM media_owner WHERE principal != ?) ORDER BY id`, principal, principal)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, id := range ids {
		needle := `%"media":"` + id + `"%`
		var n int
		if err := db.QueryRowContext(ctx, `SELECT
			(SELECT COUNT(*) FROM surface_home_widgets WHERE principal != ? AND root LIKE ?) +
			(SELECT COUNT(*) FROM surface_views WHERE body LIKE ?) +
			(SELECT COUNT(*) FROM surface_member_views WHERE principal != ? AND body LIKE ?) +
			(SELECT COUNT(*) FROM surface_sessions WHERE snapshot LIKE ?) +
			(SELECT COUNT(*) FROM messages WHERE metadata LIKE ?)`, principal, needle, needle, principal, needle, needle, `%"media_ids":%`+id+`%`).Scan(&n); err != nil {
			return nil, err
		}
		if n == 0 {
			out = append(out, id)
		}
	}
	return out, nil
}

// PurgePrincipalHome deletes member principal's home tiles, taps, media owner,
// notified phone and focus timer rows in one transaction and reports how many of each. The owner's rows
// are never purged this way.
func PurgePrincipalHome(ctx context.Context, db *sql.DB, principal string) (tiles, media int64, err error) {
	if principal == "" || principal == MediaOwnerOwner || principal == "system" {
		return 0, 0, fmt.Errorf("refusing to purge the home of %q", principal)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	r, err := tx.ExecContext(ctx, `DELETE FROM surface_home_widgets WHERE principal = ?`, principal)
	if err != nil {
		return 0, 0, err
	}
	tiles, _ = r.RowsAffected()
	r, err = tx.ExecContext(ctx, `DELETE FROM media_owner WHERE principal = ?`, principal)
	if err != nil {
		return 0, 0, err
	}
	media, _ = r.RowsAffected()
	// What they tapped on their plugin tiles, with what they typed: queue
	// rows under "<principal>:<tile id>". A database from before the queue
	// has no table.
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'surface_item_actions'`).Scan(&n); err != nil {
		return 0, 0, err
	}
	if n > 0 {
		prefix := principal + ":"
		if _, err := tx.ExecContext(ctx, `DELETE FROM surface_item_actions WHERE substr(widget_id, 1, ?) = ?`, len(prefix), prefix); err != nil {
			return 0, 0, err
		}
	}
	// Their topics: the sessions go with the member's others.
	if _, err := tx.ExecContext(ctx, `DELETE FROM topic_pointers WHERE topic_slug IN
		(SELECT slug FROM topics WHERE owner_channel = 'member' AND owner_user = ?)`, principal); err != nil {
		return 0, 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM topics WHERE owner_channel = 'member' AND owner_user = ?`, principal); err != nil {
		return 0, 0, err
	}
	// Their pages and saved views, their phones and their focus timer.
	if err := deletePrincipalRows(ctx, tx, principal, "surface_member_home", "surface_member_views",
		"push_devices", "push_activity_tokens", "focus_timers"); err != nil {
		return 0, 0, err
	}
	return tiles, media, tx.Commit()
}

// ForgetPrincipalDevices removes the phones that are notified for a member
// who may not sign in any more.
func ForgetPrincipalDevices(ctx context.Context, db *sql.DB, principal string) error {
	return deletePrincipalRows(ctx, db, principal, "push_devices", "push_activity_tokens")
}

// deletePrincipalRows deletes principal's rows of the named tables; one a
// database from before its migration lacks has none.
func deletePrincipalRows(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, principal string, tables ...string) error {
	for _, table := range tables {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM `+table+` WHERE principal = ?`, principal); err != nil {
			return err
		}
	}
	return nil
}

func queryStrings(ctx context.Context, db *sql.DB, q string, args ...interface{}) ([]string, error) {
	if db == nil {
		return nil, errors.New("the gateway database is not open")
	}
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

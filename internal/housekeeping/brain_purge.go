package housekeeping

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"time"
)

// BrainExpiredPurgeTask (brain_expired_purge) deletes expired entries
// (expires_at in the past) from every member's brain.db. Deterministic, no
// model call: members get no REM (owner decision), only this.
//
// It opens each member brain through DBCare's Opener (CareDSN: mode=rw, an
// existing file only) with raw SQL, NOT through brain.New: brain.New runs
// the brain migrations, and migration 9 depends on the configured recency
// weight, so housekeeping must never be the opener that migrates a brain.
// A brain_ltm without an expires_at column (a brain from before migration
// 5) has nothing to expire and is skipped. The delete matches the brain's
// own (brain.PruneExpired: expires_at <= now in its stored text layout).
//
// The run history holds counts only (members fold into member_brains);
// the deletion audit holds row ids, never keys or values or member ids.
type BrainExpiredPurgeTask struct {
	Care *DBCare
}

func (t *BrainExpiredPurgeTask) Spec() Spec {
	return Spec{
		Name:        "brain_expired_purge",
		Description: "Delete expired entries (TTL passed) from members' brain.db; raw SQL, no model calls, no migrations",
		Touches:     []string{"member brain.db brain_ltm (expired rows)"},
		Destructive: true, DryRun: true, Every: 24 * time.Hour, Policy: PolicyReport,
	}
}

const expiredWhere = `expires_at IS NOT NULL AND expires_at <= strftime('%Y-%m-%d %H:%M:%f', 'now')`

func (t *BrainExpiredPurgeTask) Run(ctx context.Context, dryRun bool) Result {
	care := &DBCare{Open: t.Care.Open, Targets: func() []DBTarget {
		var out []DBTarget
		for _, tg := range t.Care.Targets() {
			if tg.Kind == KindMemberBrain {
				out = append(out, tg)
			}
		}
		return out
	}}
	var ids []string
	total := 0
	res := care.eachTarget(ctx, "purged", func(ctx context.Context, _ DBTarget, db *sql.DB) (string, string, error) {
		has, err := hasColumn(ctx, db, "brain_ltm", "expires_at")
		if err != nil || !has {
			return "no expiring entries", "", err
		}
		if dryRun {
			var n int
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM brain_ltm WHERE `+expiredWhere).Scan(&n); err != nil {
				return "", "", err
			}
			total += n
			return fmt.Sprintf("would delete %d expired entries", n), "", nil
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return "", "", err
		}
		defer tx.Rollback()
		rows, err := tx.QueryContext(ctx, `SELECT rowid FROM brain_ltm WHERE `+expiredWhere)
		if err != nil {
			return "", "", err
		}
		var rowids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return "", "", err
			}
			rowids = append(rowids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return "", "", err
		}
		for _, id := range rowids {
			if _, err := tx.ExecContext(ctx, `DELETE FROM brain_ltm WHERE rowid = ? AND `+expiredWhere, id); err != nil {
				return "", "", err
			}
		}
		if err := tx.Commit(); err != nil {
			return "", "", err
		}
		for _, id := range rowids {
			ids = append(ids, strconv.FormatInt(id, 10))
		}
		total += len(rowids)
		return fmt.Sprintf("deleted %d expired entries", len(rowids)), "", nil
	})
	verb := "deleted"
	if dryRun {
		verb = "would delete"
	}
	res.Summary = fmt.Sprintf("%s %d expired member brain entries; %s", verb, total, res.Summary)
	if !dryRun {
		res.Removed = total
		if len(ids) > 0 {
			res.Deleted = []Deletion{{Kind: "member_brain_entry", IDs: ids}}
		}
	}
	return res
}

func hasColumn(ctx context.Context, db *sql.DB, table, column string) (bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

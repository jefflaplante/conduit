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
// model call. The nightly REM cycle does this too, for members with memory
// on (gateway/member_rem.go); this task also covers the others.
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
// Relationships whose endpoint was purged are deleted in the same
// transaction. Known limit: a member brain's rows in search.db (if any
// were indexed) are not purged here; the owner's REM prune has the same
// limit.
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
	total, edgesTotal := 0, 0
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
		// One statement selects and deletes (no window for a snapshot
		// that went stale between a SELECT and the DELETE).
		rows, err := tx.QueryContext(ctx, `DELETE FROM brain_ltm WHERE `+expiredWhere+` RETURNING rowid, key`)
		if err != nil {
			return "", "", err
		}
		var rowids []int64
		var keys []string
		for rows.Next() {
			var id int64
			var key string
			if err := rows.Scan(&id, &key); err != nil {
				rows.Close()
				return "", "", err
			}
			rowids = append(rowids, id)
			keys = append(keys, key)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return "", "", err
		}
		// Edges whose endpoint was purged go in the same transaction
		// (keys are used here only, never recorded).
		edges := 0
		if hasRel, err := hasColumn(ctx, tx, "brain_relationships", "key_a"); err != nil {
			return "", "", err
		} else if hasRel {
			for _, k := range keys {
				res, err := tx.ExecContext(ctx, `DELETE FROM brain_relationships WHERE key_a = ? OR key_b = ?`, k, k)
				if err != nil {
					return "", "", err
				}
				n, _ := res.RowsAffected()
				edges += int(n)
			}
		}
		if err := tx.Commit(); err != nil {
			return "", "", err
		}
		for _, id := range rowids {
			ids = append(ids, strconv.FormatInt(id, 10))
		}
		edgesTotal += edges
		total += len(rowids)
		return fmt.Sprintf("deleted %d expired entries and %d of their relationships", len(rowids), edges), "", nil
	})
	verb := "deleted"
	if dryRun {
		verb = "would delete"
	}
	res.Summary = fmt.Sprintf("%s %d expired member brain entries (%d relationships); %s", verb, total, edgesTotal, res.Summary)
	if !dryRun {
		res.Removed = total
		if len(ids) > 0 {
			res.Deleted = []Deletion{{Kind: "member_brain_entry", IDs: ids}}
		}
	}
	return res
}

// querier is what hasColumn needs (a *sql.DB or a *sql.Tx).
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func hasColumn(ctx context.Context, db querier, table, column string) (bool, error) {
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

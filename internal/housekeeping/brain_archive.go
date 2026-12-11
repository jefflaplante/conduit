package housekeeping

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"time"
)

// BrainArchiveRetentionTask (brain_archive_retention) deletes brain_archive
// rows archived more than Days ago from the owner's brain.db and every
// member's. brain_archive is where every other brain bound puts what it
// removes (eviction, cold and low-salience prune, consolidation), so
// without this it only grows.
//
// Raw SQL through DBCare's Opener (mode=rw, existing files only), never
// brain.New: that would run the brain migrations, and migration 9 depends
// on the configured recency weight.
//
// The age column archived_at is written by every brain writer as SQLite's
// datetime('now') ("YYYY-MM-DD HH:MM:SS", UTC). It is compared with
// julianday() on both sides, never as text against a bound time.Time; a
// value julianday cannot read (NULL) is kept and counted. Deletion goes by
// rowid in batches, each re-checking the age in the same statement:
// INSERT OR REPLACE on the key replaces a row, and the new row can take
// the old rowid.
//
// History and report: members fold into member_brains (counts only, no
// ids, no paths). Deletion audit: row ids, owner and member rows under
// separate kinds; never keys or values.
type BrainArchiveRetentionTask struct {
	Care *DBCare
	// Days is the age (maintenance.retention.brain_archive_days); 0 keeps
	// every row.
	Days      int
	Now       func() time.Time
	BatchSize int
}

// DefaultBrainArchiveDays is the approved default age.
const DefaultBrainArchiveDays = 180

func (t *BrainArchiveRetentionTask) Spec() Spec {
	return Spec{
		Name:        "brain_archive_retention",
		Description: fmt.Sprintf("Delete brain_archive rows archived more than %d days ago from the owner's and members' brain.db; raw SQL, no migrations", t.Days),
		Touches:     []string{"brain.db brain_archive", "member brain.db brain_archive"},
		Destructive: true, DryRun: true, Every: 7 * 24 * time.Hour, Policy: PolicyReport,
	}
}

func (t *BrainArchiveRetentionTask) now() time.Time {
	if t.Now != nil {
		return t.Now().UTC()
	}
	return time.Now().UTC()
}

// brainCare is Care limited to the owner's and members' brains.
func (t *BrainArchiveRetentionTask) brainCare() *DBCare {
	return &DBCare{Open: t.Care.Open, Targets: func() []DBTarget {
		var out []DBTarget
		for _, tg := range t.Care.Targets() {
			if tg.Kind == KindBrain || tg.Kind == KindMemberBrain {
				out = append(out, tg)
			}
		}
		return out
	}}
}

// archiveAgeCond is true for a row archived before the bound cutoff.
const archiveAgeCond = `julianday(archived_at) < julianday(?)`

// sqliteTime renders t as datetime('now') does.
func sqliteTime(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05") }

// archiveStats reads one brain's archive: rows, rows past the cutoff,
// unreadable times, and the oldest time (of the eligible rows, or of any
// row when none is eligible).
type archiveStats struct {
	rows, eligible, unreadable int
	oldest                     time.Time
}

func readArchiveStats(ctx context.Context, db *sql.DB, cutoff string) (archiveStats, bool, error) {
	var st archiveStats
	has, err := hasColumn(ctx, db, "brain_archive", "archived_at")
	if err != nil || !has {
		return st, false, err
	}
	var oldEligible, oldAny sql.NullString
	err = db.QueryRowContext(ctx, `SELECT COUNT(*),
		COALESCE(SUM(`+archiveAgeCond+`), 0),
		COALESCE(SUM(julianday(archived_at) IS NULL), 0),
		datetime(MIN(CASE WHEN `+archiveAgeCond+` THEN julianday(archived_at) END)),
		datetime(MIN(julianday(archived_at)))
		FROM brain_archive`, cutoff, cutoff).Scan(&st.rows, &st.eligible, &st.unreadable, &oldEligible, &oldAny)
	if err != nil {
		return st, true, err
	}
	pick := oldAny
	if st.eligible > 0 {
		pick = oldEligible
	}
	if pick.Valid {
		if ts, err := time.Parse("2006-01-02 15:04:05", pick.String); err == nil {
			st.oldest = ts
		}
	}
	return st, true, nil
}

// Plan reports what a run would delete now, summed over the brains.
func (t *BrainArchiveRetentionTask) Plan(ctx context.Context) RetentionPlan {
	now := t.now()
	p := RetentionPlan{Task: "brain_archive_retention", Policy: PolicyReport, Days: t.Days, Configured: true}
	cutoff := sqliteTime(retentionCutoff(now, t.Days))
	if t.Days == 0 {
		cutoff = "0000-01-01 00:00:00" // nothing is older
		p.Detail = "keep forever (days 0)"
	}
	var oldest, oldestAny time.Time
	res := t.brainCare().eachTarget(ctx, "planned", func(ctx context.Context, _ DBTarget, db *sql.DB) (string, string, error) {
		st, ok, err := readArchiveStats(ctx, db, cutoff)
		if err != nil || !ok {
			return "no brain_archive", "", err
		}
		p.Rows += st.rows
		p.Eligible += st.eligible
		p.Kept += st.unreadable
		if !st.oldest.IsZero() {
			if st.eligible > 0 && (oldest.IsZero() || st.oldest.Before(oldest)) {
				oldest = st.oldest
			}
			if oldestAny.IsZero() || st.oldest.Before(oldestAny) {
				oldestAny = st.oldest
			}
		}
		return "", "", nil
	})
	if !res.OK {
		p.Error = res.Summary
	}
	if p.Eligible > 0 {
		p.SetOldest(oldest, now)
	} else {
		p.SetOldest(oldestAny, now)
	}
	return p
}

func (t *BrainArchiveRetentionTask) Run(ctx context.Context, dryRun bool) Result {
	if t.Days == 0 {
		return Result{OK: true, Summary: "keep forever: maintenance.retention.brain_archive_days is 0"}
	}
	cutoff := sqliteTime(retentionCutoff(t.now(), t.Days))
	var ownerIDs, memberIDs []string
	total := 0
	res := t.brainCare().eachTarget(ctx, "checked", func(ctx context.Context, tg DBTarget, db *sql.DB) (string, string, error) {
		st, ok, err := readArchiveStats(ctx, db, cutoff)
		if err != nil || !ok {
			return "no brain_archive", "", err
		}
		if dryRun {
			total += st.eligible
			return fmt.Sprintf("would delete %d of %d archived entries", st.eligible, st.rows), "", nil
		}
		if st.eligible == 0 {
			return fmt.Sprintf("nothing older than %d days (%d archived entries)", t.Days, st.rows), "", nil
		}
		ids, err := queryIDs(ctx, db, `SELECT rowid FROM brain_archive WHERE `+archiveAgeCond, cutoff)
		if err != nil {
			return "", "", err
		}
		deleted, batches, err := DeleteByIDs(ctx, db, "brain_archive", "rowid", ids, t.BatchSize, archiveAgeCond, cutoff)
		// What was deleted is audited even when a later batch failed.
		strs := make([]string, len(deleted))
		for i, id := range deleted {
			strs[i] = strconv.FormatInt(id, 10)
		}
		if tg.Kind == KindMemberBrain {
			memberIDs = append(memberIDs, strs...)
		} else {
			ownerIDs = append(ownerIDs, strs...)
		}
		total += len(deleted)
		if err != nil {
			return "", "", fmt.Errorf("after deleting %d archived entries: %w", len(deleted), err)
		}
		return fmt.Sprintf("deleted %d of %d archived entries in %d batch(es)", len(deleted), st.rows, batches), "", nil
	})
	verb := "deleted"
	if dryRun {
		verb = "would delete"
	}
	res.Summary = fmt.Sprintf("%s %d brain_archive rows older than %d days; %s", verb, total, t.Days, res.Summary)
	if !dryRun {
		res.Removed = total
		if len(ownerIDs) > 0 {
			res.Deleted = append(res.Deleted, Deletion{Kind: "brain_archive_entry", IDs: ownerIDs})
		}
		if len(memberIDs) > 0 {
			res.Deleted = append(res.Deleted, Deletion{Kind: "member_brain_archive_entry", IDs: memberIDs})
		}
	}
	return res
}

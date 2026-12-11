package housekeeping

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Retention tasks (Phase C): each deletes rows older than an age the owner
// can configure. Every one is destructive, supports a dry run, starts with
// policy report (session_retention_human: off) and deletes in bounded
// batches, one short statement or transaction each, so a large backlog
// never holds the write lock for long (the gateway's busy timeout is 5 s).
// The report shows what each would delete now (RetentionPlanner).

// RetentionTaskNames are the Phase C retention tasks. Thread memos have no
// task: they are kept forever (owner decision); the report counts them.
var RetentionTaskNames = []string{"brain_archive_retention", "alert_history_retention", "dlq_retention", "session_retention_human"}

// DefaultRetentionBatch is how many rows one batch deletes.
const DefaultRetentionBatch = 500

// RetentionPlan is what a retention task would delete if it ran now. It
// holds counts and times, never content or member ids.
type RetentionPlan struct {
	Task   string `json:"task"`
	Policy Policy `json:"policy"`
	// Days is the configured age; 0 means keep forever (nothing deleted).
	Days int `json:"days"`
	// Configured is false when the task has nothing to act on until the
	// owner configures it (session_retention_human without prefixes).
	Configured bool `json:"configured"`
	// Rows is how many rows the store holds; Eligible how many a run would
	// delete now; Kept how many are kept whatever their age (a timestamp
	// that cannot be read, a session that belongs to a thread...).
	Rows     int `json:"rows"`
	Eligible int `json:"eligible"`
	Kept     int `json:"kept,omitempty"`
	// Oldest is the oldest timestamp a run would delete (or, with nothing
	// eligible, the oldest row's), and OldestAgeDays its age.
	Oldest        *time.Time `json:"oldest,omitempty"`
	OldestAgeDays int        `json:"oldest_age_days,omitempty"`
	// Bytes is the stored size, when the plan measures it (thread memos).
	Bytes  int64  `json:"bytes,omitempty"`
	Detail string `json:"detail,omitempty"`
	Error  string `json:"error,omitempty"`
}

// RetentionPlanner is a task that can say what it would delete now. Plan
// only reads.
type RetentionPlanner interface {
	Plan(ctx context.Context) RetentionPlan
}

// SetOldest records t as the plan's oldest time and age at now.
func (p *RetentionPlan) SetOldest(t, now time.Time) {
	if t.IsZero() {
		return
	}
	u := t.UTC()
	p.Oldest = &u
	p.OldestAgeDays = int(now.Sub(u).Hours() / 24)
}

// retentionCutoff is now minus days.
func retentionCutoff(now time.Time, days int) time.Time {
	return now.UTC().AddDate(0, 0, -days)
}

// TableRetention is a retention task over one gateway.db table with an
// INTEGER id column and a timestamp column (alert_history,
// ingest_dlq). Timestamps are read as text and parsed in Go with Parse
// (the caller passes database.ParseStoredTime): these columns hold
// SQLite's CURRENT_TIMESTAMP or a time.Time the driver stored as Go's
// time.String(), which do not compare correctly as text. A row whose
// timestamp does not parse is kept. Deletion is by id, in batches of one
// DELETE ... RETURNING statement each; the ids are AUTOINCREMENT, never
// reused, so an id selected by the plan is still the same row.
type TableRetention struct {
	S Spec
	// DB is the gateway database (borrowed).
	DB                          *sql.DB
	Table, IDColumn, TimeColumn string
	// Kind names the deleted rows in the deletion audit.
	Kind string
	// Days is the age; 0 keeps everything.
	Days      int
	Parse     func(string) (time.Time, bool)
	Now       func() time.Time
	BatchSize int
}

func (t *TableRetention) Spec() Spec { return t.S }

func (t *TableRetention) now() time.Time {
	if t.Now != nil {
		return t.Now().UTC()
	}
	return time.Now().UTC()
}

// tableScan is what a scan of the table found.
type tableScan struct {
	rows, kept int
	ids        []int64
	oldestDel  time.Time
	oldestAny  time.Time
}

func (t *TableRetention) scan(ctx context.Context, cutoff time.Time) (*tableScan, bool, error) {
	if t.DB == nil {
		return nil, false, errors.New("no database")
	}
	ok, err := tableExists(ctx, t.DB, t.Table)
	if err != nil || !ok {
		return nil, false, err
	}
	q := fmt.Sprintf(`SELECT %s, CAST(%s AS TEXT) FROM %s`, quoteIdent(t.IDColumn), quoteIdent(t.TimeColumn), quoteIdent(t.Table))
	rows, err := t.DB.QueryContext(ctx, q)
	if err != nil {
		return nil, true, err
	}
	defer rows.Close()
	sc := &tableScan{}
	for rows.Next() {
		var id int64
		var ts sql.NullString
		if err := rows.Scan(&id, &ts); err != nil {
			return nil, true, err
		}
		sc.rows++
		at, ok := time.Time{}, false
		if ts.Valid && t.Parse != nil {
			at, ok = t.Parse(ts.String)
		}
		if !ok {
			sc.kept++ // unreadable timestamp: kept, whatever its age
			continue
		}
		at = at.UTC()
		if sc.oldestAny.IsZero() || at.Before(sc.oldestAny) {
			sc.oldestAny = at
		}
		if at.Before(cutoff) {
			sc.ids = append(sc.ids, id)
			if sc.oldestDel.IsZero() || at.Before(sc.oldestDel) {
				sc.oldestDel = at
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, true, err
	}
	return sc, true, nil
}

// Plan reports what a run would delete now. Unreadable timestamps are
// counted as kept.
func (t *TableRetention) Plan(ctx context.Context) RetentionPlan {
	now := t.now()
	p := RetentionPlan{Task: t.S.Name, Policy: t.S.Policy, Days: t.Days, Configured: true}
	cutoff := retentionCutoff(now, t.Days)
	if t.Days == 0 {
		cutoff = time.Time{} // nothing is old enough
	}
	sc, exists, err := t.scan(ctx, cutoff)
	switch {
	case err != nil:
		p.Error = err.Error()
		return p
	case !exists:
		p.Detail = "table " + t.Table + " does not exist"
		return p
	}
	p.Rows, p.Eligible = sc.rows, len(sc.ids)
	p.Kept = sc.kept
	if p.Eligible > 0 {
		p.SetOldest(sc.oldestDel, now)
	} else {
		p.SetOldest(sc.oldestAny, now)
	}
	if t.Days == 0 {
		p.Detail = "keep forever (days 0)"
	}
	return p
}

func (t *TableRetention) Run(ctx context.Context, dryRun bool) Result {
	if t.Days == 0 {
		return Result{OK: true, Summary: fmt.Sprintf("keep forever: %s retention is 0 days", t.Table)}
	}
	now := t.now()
	sc, exists, err := t.scan(ctx, retentionCutoff(now, t.Days))
	switch {
	case err != nil:
		return Result{OK: false, Summary: err.Error(), Err: err}
	case !exists:
		return Result{OK: true, Summary: "table " + t.Table + " does not exist; nothing to do"}
	}
	details := map[string]any{"table": t.Table, "rows": sc.rows, "eligible": len(sc.ids), "unreadable_kept": sc.kept, "days": t.Days}
	if dryRun || len(sc.ids) == 0 {
		verb := "would delete"
		if !dryRun {
			verb = "deleted"
		}
		return Result{OK: true, Details: details,
			Summary: fmt.Sprintf("%s %d of %d %s rows older than %d days", verb, len(sc.ids), sc.rows, t.Table, t.Days)}
	}
	deleted, batches, err := DeleteByIDs(ctx, t.DB, t.Table, t.IDColumn, sc.ids, t.BatchSize, "")
	details["batches"] = batches
	res := Result{OK: err == nil, Details: details, Removed: len(deleted),
		Summary: fmt.Sprintf("deleted %d of %d %s rows older than %d days in %d batch(es)", len(deleted), sc.rows, t.Table, t.Days, batches)}
	if len(deleted) > 0 {
		res.Deleted = []Deletion{{Kind: t.Kind, IDs: formatIDs(deleted)}}
	}
	if err != nil {
		res.Err = err
		res.Summary += "; stopped: " + err.Error()
	}
	return res
}

func formatIDs(ids []int64) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = strconv.FormatInt(id, 10)
	}
	return out
}

// DeleteByIDs deletes rows of table by integer id in batches of batch
// (DefaultRetentionBatch when <= 0): one DELETE ... RETURNING statement per
// batch, its own short write. cond, when set, is an extra condition every
// deleted row must still meet (a re-check of the age against rows that
// changed since the plan); condArgs bind its placeholders. It stops at
// the first error or when ctx ends, returning what it deleted so far (so
// the caller can audit it) and how many batches ran. A busy database is
// retried with a short backoff while ctx lives; each attempt waits at most
// the connection's busy timeout.
func DeleteByIDs(ctx context.Context, db *sql.DB, table, idCol string, ids []int64, batch int, cond string, condArgs ...any) ([]int64, int, error) {
	if batch <= 0 {
		batch = DefaultRetentionBatch
	}
	var deleted []int64
	batches := 0
	for start := 0; start < len(ids); start += batch {
		if err := ctx.Err(); err != nil {
			return deleted, batches, err
		}
		part := ids[start:min(start+batch, len(ids))]
		q := fmt.Sprintf(`DELETE FROM %s WHERE %s IN (?%s)`, quoteIdent(table), quoteIdent(idCol), strings.Repeat(",?", len(part)-1))
		args := make([]any, 0, len(part)+len(condArgs))
		for _, id := range part {
			args = append(args, id)
		}
		if cond != "" {
			q += " AND (" + cond + ")"
			args = append(args, condArgs...)
		}
		q += " RETURNING " + quoteIdent(idCol)
		var got []int64
		err := RetryBusy(ctx, func() error {
			var err error
			got, err = queryIDs(ctx, db, q, args...)
			return err
		})
		if err != nil {
			return deleted, batches, fmt.Errorf("delete batch %d from %s: %w", batches+1, table, err)
		}
		batches++
		deleted = append(deleted, got...)
	}
	return deleted, batches, nil
}

func queryIDs(ctx context.Context, db *sql.DB, q string, args ...any) ([]int64, error) {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// RetryBusy runs fn again while it fails with SQLite's busy or locked
// error and ctx lives (backoff 50 ms doubling, at most 1 s). Each attempt
// already waits up to the connection's busy timeout, so a task's timeout
// bounds the whole wait to that timeout plus one busy timeout.
func RetryBusy(ctx context.Context, fn func() error) error {
	backoff := 50 * time.Millisecond
	for {
		err := fn()
		if err == nil || !isBusy(err) {
			return err
		}
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return fmt.Errorf("%w (gave up: %v)", err, ctx.Err())
		case <-t.C:
		}
		backoff = min(backoff*2, time.Second)
	}
}

// tableExists reports whether db has an ordinary table named name.
func tableExists(ctx context.Context, db querier, name string) (bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?`, name)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	found := rows.Next()
	return found, rows.Err()
}

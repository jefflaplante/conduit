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
	// MemberSessions counts members' sessions under a configured prefix,
	// skipped whatever their age (session_retention_human: owner only).
	MemberSessions int `json:"member_sessions,omitempty"`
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
// INTEGER id column and a timestamp column (alert_history, ingest_dlq).
// These columns hold SQLite's CURRENT_TIMESTAMP or a time.Time the driver
// stored as Go's time.String(); neither compares correctly as text with a
// bound time.
//
// Rows whose text is a UTC date-time ("YYYY-MM-DD HH:MM:SS", optional
// fraction, then nothing, "Z", "+00:00", " +0000" or " +0000 UTC": what
// both writers produce, since the auditor binds a UTC time) are judged in
// SQL with julianday() of their first 19 characters, so plans are COUNT
// and MIN aggregates and a run selects ids a batch at a time. Any other
// text (a zone other than UTC, RFC 3339 with a T, garbage) is read into Go
// and parsed with Parse (the caller passes database.ParseStoredTime); a
// row that does not parse is kept. Deletion is by id, one DELETE ...
// RETURNING statement per batch, re-checking the age for the SQL-judged
// rows; the ids are AUTOINCREMENT, never reused.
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

// utcDateTimeGlob matches text starting with a SQLite date-time.
const utcDateTimeGlob = `[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9] [0-9][0-9]:[0-9][0-9]:[0-9][0-9]*`

// utcSafeSQL is 1 when col holds a UTC date-time whose first 19
// characters julianday() reads correctly, else 0 (NULL included).
func utcSafeSQL(col string) string {
	c := "CAST(" + col + " AS TEXT)"
	rest := "substr(" + c + ", 20)"
	return `COALESCE((` + c + ` GLOB '` + utcDateTimeGlob + `' AND (length(` + c + `) = 19 OR substr(` + c + `, 20, 1) IN ('.', ' ', 'Z', '+'))` +
		` AND rtrim(replace(replace(replace(replace(` + rest + `, ' +0000 UTC', ''), ' +0000', ''), '+00:00', ''), 'Z', ''), '.0123456789') = ''), 0)`
}

// julianSQL is julianday() of col's first 19 characters.
func julianSQL(col string) string { return "julianday(substr(CAST(" + col + " AS TEXT), 1, 19))" }

// tableScan is what a plan of the table found.
type tableScan struct {
	rows, eligible, kept int
	oldestDel, oldestAny time.Time
	// otherIDs are the eligible rows judged in Go (not UTC date-time text).
	otherIDs []int64
}

// cond returns the SQL condition "judged in SQL and older than cutoff".
func (t *TableRetention) oldCond() string {
	return utcSafeSQL(t.TimeColumn) + " = 1 AND " + julianSQL(t.TimeColumn) + " < julianday(?)"
}

func parseSQLiteTime(v sql.NullString) time.Time {
	if !v.Valid {
		return time.Time{}
	}
	ts, err := time.Parse("2006-01-02 15:04:05", v.String)
	if err != nil {
		return time.Time{}
	}
	return ts
}

func (t *TableRetention) scan(ctx context.Context, cutoff time.Time) (*tableScan, bool, error) {
	if t.DB == nil {
		return nil, false, errors.New("no database")
	}
	ok, err := tableExists(ctx, t.DB, t.Table)
	if err != nil || !ok {
		return nil, false, err
	}
	cut := cutoff.UTC().Format("2006-01-02 15:04:05")
	safe, jd := utcSafeSQL(t.TimeColumn), julianSQL(t.TimeColumn)
	var minAny, minDel sql.NullString
	sc := &tableScan{}
	var other int
	err = t.DB.QueryRowContext(ctx, `SELECT COUNT(*),
		COALESCE(SUM(`+safe+` = 1 AND `+jd+` < julianday(?)), 0),
		COALESCE(SUM(`+safe+` = 0), 0),
		datetime(MIN(CASE WHEN `+safe+` = 1 THEN `+jd+` END)),
		datetime(MIN(CASE WHEN `+safe+` = 1 AND `+jd+` < julianday(?) THEN `+jd+` END))
		FROM `+quoteIdent(t.Table), cut, cut).Scan(&sc.rows, &sc.eligible, &other, &minAny, &minDel)
	if err != nil {
		return nil, true, err
	}
	sc.oldestAny, sc.oldestDel = parseSQLiteTime(minAny), parseSQLiteTime(minDel)
	if other == 0 {
		return sc, true, nil
	}
	// The rows SQL cannot judge: few, read and parsed one by one.
	rows, err := t.DB.QueryContext(ctx, fmt.Sprintf(`SELECT %s, CAST(%s AS TEXT) FROM %s WHERE %s = 0`,
		quoteIdent(t.IDColumn), quoteIdent(t.TimeColumn), quoteIdent(t.Table), safe))
	if err != nil {
		return nil, true, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var ts sql.NullString
		if err := rows.Scan(&id, &ts); err != nil {
			return nil, true, err
		}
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
			sc.eligible++
			sc.otherIDs = append(sc.otherIDs, id)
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

// Plan reports what a run would delete now: aggregates, no ids.
// Unreadable timestamps are counted as kept.
func (t *TableRetention) Plan(ctx context.Context) RetentionPlan {
	now := t.now()
	p := RetentionPlan{Task: t.S.Name, Policy: t.S.Policy, Days: t.Days, Configured: true}
	cutoff := retentionCutoff(now, t.Days)
	if t.Days == 0 {
		cutoff = time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC) // nothing is old enough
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
	p.Rows, p.Eligible, p.Kept = sc.rows, sc.eligible, sc.kept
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
	cutoff := retentionCutoff(t.now(), t.Days)
	sc, exists, err := t.scan(ctx, cutoff)
	switch {
	case err != nil:
		return Result{OK: false, Summary: err.Error(), Err: err}
	case !exists:
		return Result{OK: true, Summary: "table " + t.Table + " does not exist; nothing to do"}
	}
	details := map[string]any{"table": t.Table, "rows": sc.rows, "eligible": sc.eligible, "unreadable_kept": sc.kept, "days": t.Days}
	if dryRun || sc.eligible == 0 {
		verb := "would delete"
		if !dryRun {
			verb = "deleted"
		}
		return Result{OK: true, Details: details,
			Summary: fmt.Sprintf("%s %d of %d %s rows older than %d days", verb, sc.eligible, sc.rows, t.Table, t.Days)}
	}
	deleted, batches, err := t.deleteOld(ctx, cutoff, sc.otherIDs)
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

// deleteOld deletes the SQL-judged old rows a batch at a time (ids
// selected per batch, the age re-checked in the DELETE), then the
// Go-judged ones by id.
func (t *TableRetention) deleteOld(ctx context.Context, cutoff time.Time, otherIDs []int64) ([]int64, int, error) {
	batch := t.BatchSize
	if batch <= 0 {
		batch = DefaultRetentionBatch
	}
	cut := cutoff.UTC().Format("2006-01-02 15:04:05")
	var deleted []int64
	batches := 0
	after := int64(-1 << 63)
	sel := fmt.Sprintf(`SELECT %s FROM %s WHERE %s AND %s > ? ORDER BY %s LIMIT ?`,
		quoteIdent(t.IDColumn), quoteIdent(t.Table), t.oldCond(), quoteIdent(t.IDColumn), quoteIdent(t.IDColumn))
	for {
		if err := ctx.Err(); err != nil {
			return deleted, batches, err
		}
		ids, err := queryIDs(ctx, t.DB, sel, cut, after, batch)
		if err != nil {
			return deleted, batches, err
		}
		if len(ids) == 0 {
			break
		}
		after = ids[len(ids)-1]
		got, n, err := DeleteByIDs(ctx, t.DB, t.Table, t.IDColumn, ids, batch, t.oldCond(), cut)
		deleted, batches = append(deleted, got...), batches+n
		if err != nil {
			return deleted, batches, err
		}
	}
	got, n, err := DeleteByIDs(ctx, t.DB, t.Table, t.IDColumn, otherIDs, batch, "")
	return append(deleted, got...), batches + n, err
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

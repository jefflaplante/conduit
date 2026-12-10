package housekeeping

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Outcome of one task run.
type Outcome string

const (
	OutcomeOK      Outcome = "ok"
	OutcomeFailed  Outcome = "failed"
	OutcomeSkipped Outcome = "skipped"
)

// Trigger names who started a run.
type Trigger string

const (
	TriggerScheduler Trigger = "scheduler"
	TriggerCLI       Trigger = "cli"
)

// Run is one recorded task run.
type Run struct {
	ID        int64           `json:"id,omitempty"`
	Task      string          `json:"task"`
	Trigger   Trigger         `json:"trigger"`
	Holder    string          `json:"holder"`
	Started   time.Time       `json:"started"`
	Finished  time.Time       `json:"finished"`
	Outcome   Outcome         `json:"outcome"`
	DryRun    bool            `json:"dry_run,omitempty"`
	Summary   string          `json:"summary"`
	Removed   int             `json:"removed,omitempty"`
	Reclaimed int64           `json:"reclaimed_bytes,omitempty"`
	Details   json.RawMessage `json:"details,omitempty"`
	// Warnings are the task's warnings (kept in the details column).
	Warnings []string `json:"warnings,omitempty"`
}

// Duration is Finished - Started.
func (r Run) Duration() time.Duration { return r.Finished.Sub(r.Started) }

// History stores runs. SQLHistory is the gateway.db implementation; tests
// use an in-memory one.
type History interface {
	Record(ctx context.Context, r Run) error
	// States returns the due-ness state of every task that has runs.
	States(ctx context.Context) (map[string]TaskState, error)
	// Latest returns the newest run of task with a non-empty Details, or
	// nil (the previous inventory, for growth).
	Latest(ctx context.Context, task string) (*Run, error)
}

// KeepRunsPerTask bounds the history: older rows of a task are deleted when
// a new one is recorded.
const KeepRunsPerTask = 100

// maxSummary and maxDetails bound one row.
const (
	maxSummary = 2048
	maxDetails = 256 << 10
)

// schemaSQL creates the housekeeping tables in gateway.db (gateway DB
// migration 24, and EnsureSchema as the fallback for a database opened
// without migrating). An older binary ignores them. Times are Unix
// nanoseconds (UTC), compared as integers. The lease table also holds the
// waiter row (name LeaseName+WaiterSuffix) a CLI run writes while it waits.
const schemaSQL = `
CREATE TABLE IF NOT EXISTS housekeeping_runs (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	task        TEXT NOT NULL,
	via         TEXT NOT NULL,
	holder      TEXT NOT NULL DEFAULT '',
	started_ns  INTEGER NOT NULL,
	finished_ns INTEGER NOT NULL,
	outcome     TEXT NOT NULL,
	dry_run     INTEGER NOT NULL DEFAULT 0,
	summary     TEXT NOT NULL DEFAULT '',
	removed     INTEGER NOT NULL DEFAULT 0,
	reclaimed   INTEGER NOT NULL DEFAULT 0,
	details     TEXT
);
CREATE INDEX IF NOT EXISTS idx_housekeeping_runs_task ON housekeeping_runs(task, id);
CREATE TABLE IF NOT EXISTS housekeeping_lease (
	name        TEXT PRIMARY KEY,
	holder      TEXT NOT NULL,
	acquired_ns INTEGER NOT NULL,
	expires_ns  INTEGER NOT NULL
);`

// SchemaStatements are the statements that create the housekeeping tables
// (CREATE ... IF NOT EXISTS, so replaying them is a no-op). Gateway DB
// migration 24 runs them; EnsureSchema runs them for a database that was
// opened without migrating.
func SchemaStatements() []string {
	var out []string
	for _, stmt := range strings.Split(schemaSQL, ";") {
		if strings.TrimSpace(stmt) != "" {
			out = append(out, strings.TrimSpace(stmt))
		}
	}
	return out
}

// EnsureSchema creates the housekeeping tables if they are missing.
func EnsureSchema(ctx context.Context, db *sql.DB) error {
	for _, stmt := range SchemaStatements() {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("housekeeping schema: %w", err)
		}
	}
	return nil
}

// HasSchema reports whether the history table exists (read-only callers
// such as `maintenance report` do not create it).
func HasSchema(ctx context.Context, db *sql.DB) bool {
	var n int
	err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'housekeeping_runs'`).Scan(&n)
	return err == nil && n == 1
}

// SQLHistory keeps runs in gateway.db.
type SQLHistory struct{ db *sql.DB }

// NewSQLHistory returns a history over db; call EnsureSchema first when
// recording.
func NewSQLHistory(db *sql.DB) *SQLHistory { return &SQLHistory{db: db} }

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && cut < len(s) && s[cut]&0xC0 == 0x80 {
		cut-- // keep the UTF-8 sequence whole
	}
	return s[:cut]
}

// Record inserts r and trims the task's history to KeepRunsPerTask rows,
// in one transaction.
func (h *SQLHistory) Record(ctx context.Context, r Run) error {
	var details any
	if len(r.Details) > 0 && len(r.Details) <= maxDetails {
		details = string(r.Details)
	}
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO housekeeping_runs
		(task, via, holder, started_ns, finished_ns, outcome, dry_run, summary, removed, reclaimed, details)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.Task, string(r.Trigger), r.Holder, r.Started.UnixNano(), r.Finished.UnixNano(), string(r.Outcome),
		boolInt(r.DryRun), truncate(r.Summary, maxSummary), r.Removed, r.Reclaimed, details); err != nil {
		return fmt.Errorf("record housekeeping run: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM housekeeping_runs WHERE task = ? AND id NOT IN
		(SELECT id FROM housekeeping_runs WHERE task = ? ORDER BY id DESC LIMIT ?)`,
		r.Task, r.Task, KeepRunsPerTask); err != nil {
		return fmt.Errorf("trim housekeeping runs: %w", err)
	}
	return tx.Commit()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

const runColumns = `id, task, via, holder, started_ns, finished_ns, outcome, dry_run, summary, removed, reclaimed, details`

func scanRun(sc interface{ Scan(...any) error }) (Run, error) {
	var (
		r                Run
		trig, out        string
		start, fin       int64
		dry              int
		details          sql.NullString
		removed, reclaim int64
	)
	if err := sc.Scan(&r.ID, &r.Task, &trig, &r.Holder, &start, &fin, &out, &dry, &r.Summary, &removed, &reclaim, &details); err != nil {
		return Run{}, err
	}
	r.Trigger, r.Outcome, r.DryRun = Trigger(trig), Outcome(out), dry != 0
	r.Started, r.Finished = time.Unix(0, start).UTC(), time.Unix(0, fin).UTC()
	r.Removed, r.Reclaimed = int(removed), reclaim
	if details.Valid && details.String != "" {
		r.Details = json.RawMessage(details.String)
		var w struct {
			Warnings []string `json:"warnings"`
		}
		if json.Unmarshal(r.Details, &w) == nil {
			r.Warnings = w.Warnings
		}
	}
	return r, nil
}

// States reads the newest runs of every task (skipped runs ignored) and
// folds them into TaskState: last run, last success, failure streak.
func (h *SQLHistory) States(ctx context.Context) (map[string]TaskState, error) {
	rows, err := h.db.QueryContext(ctx, `SELECT `+runColumns+` FROM housekeeping_runs
		WHERE outcome != 'skipped' ORDER BY task, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var runs []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		r.Details = nil // not needed for due-ness
		runs = append(runs, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return FoldStates(runs), nil
}

// FoldStates builds TaskStates from runs ordered newest first per task
// (any task order). Skipped runs are ignored. A recorded dry run counts: it
// is a report-policy run, which is all the task is meant to do (a
// `--dry-run` request records nothing).
func FoldStates(runs []Run) map[string]TaskState {
	out := map[string]TaskState{}
	streakDone := map[string]bool{}
	for i := range runs {
		r := runs[i]
		if r.Outcome == OutcomeSkipped {
			continue
		}
		st := out[r.Task]
		if st.LastRun == nil {
			st.LastRun = &r
		}
		if r.Outcome == OutcomeOK {
			if st.LastSuccess == nil {
				st.LastSuccess = &r
			}
			streakDone[r.Task] = true
		} else if !streakDone[r.Task] {
			st.FailStreak++
		}
		out[r.Task] = st
	}
	return out
}

// Latest returns the newest run of task that carries details.
func (h *SQLHistory) Latest(ctx context.Context, task string) (*Run, error) {
	row := h.db.QueryRowContext(ctx, `SELECT `+runColumns+` FROM housekeeping_runs
		WHERE task = ? AND details IS NOT NULL AND outcome = 'ok' ORDER BY id DESC LIMIT 1`, task)
	r, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// Recent returns the newest limit runs of all tasks, newest first.
func (h *SQLHistory) Recent(ctx context.Context, limit int) ([]Run, error) {
	rows, err := h.db.QueryContext(ctx, `SELECT `+runColumns+` FROM housekeeping_runs ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		r.Details = nil
		out = append(out, r)
	}
	return out, rows.Err()
}

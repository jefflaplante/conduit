package housekeeping

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"
)

// Kinds of database a target can be.
const (
	KindGateway     = "gateway"
	KindSearch      = "search"
	KindBrain       = "brain"
	KindMemberBrain = "member_brain"
	KindShared      = "shared"
	KindVector      = "vector"
)

// DBTarget is one SQLite database housekeeping looks after.
type DBTarget struct {
	// Name is unique in a target list: "gateway", "brain",
	// "member_brain:m_alex", ...
	Name string `json:"name"`
	Kind string `json:"kind"`
	Path string `json:"path"`
	// Member is the member id for a member's own store. Owner tooling
	// reports sizes and counts for it, never content.
	Member string `json:"member,omitempty"`
	// DB is an already open handle (the gateway's own gateway.db). It is
	// borrowed: never closed here. When nil, the file is opened with the
	// Opener for the task and closed after.
	DB *sql.DB `json:"-"`
}

// Opener opens an existing database file with the caller's driver and DSN.
type Opener func(path string) (*sql.DB, error)

// ErrMissing is returned for a target whose file does not exist: nothing
// here ever creates a database.
var ErrMissing = errors.New("database file does not exist")

// withDB runs fn on t's database.
func withDB(t DBTarget, open Opener, fn func(*sql.DB) error) error {
	if t.DB != nil {
		return fn(t.DB)
	}
	if _, err := os.Stat(t.Path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ErrMissing
		}
		return err
	}
	if open == nil {
		return errors.New("no database opener")
	}
	db, err := open(t.Path)
	if err != nil {
		return err
	}
	defer db.Close()
	return fn(db)
}

// DBCare holds what the database tasks share.
type DBCare struct {
	Targets func() []DBTarget
	Open    Opener
	// WALTruncateBytes: a WAL larger than this is truncated after the
	// passive checkpoint (0 = DefaultWALTruncateBytes).
	WALTruncateBytes int64
	// FullIntegrity makes db_integrity run integrity_check instead of
	// quick_check (`run-task db_integrity --full`).
	FullIntegrity bool
}

// DefaultWALTruncateBytes is the WAL size above which db_optimize runs a
// TRUNCATE checkpoint.
const DefaultWALTruncateBytes = 64 << 20

// DBOutcome is one target's line in a task's details.
type DBOutcome struct {
	Target   string `json:"target"`
	OK       bool   `json:"ok"`
	Skipped  bool   `json:"skipped,omitempty"`
	Detail   string `json:"detail"`
	WALAfter int64  `json:"wal_bytes_after,omitempty"`
}

// eachTarget runs fn on every target and folds the outcomes into a Result.
// A missing file is skipped, not a failure; a failure on one target does
// not stop the others.
func (c *DBCare) eachTarget(ctx context.Context, verb string, fn func(context.Context, DBTarget, *sql.DB) (string, error)) Result {
	var (
		outs   []DBOutcome
		failed []string
		done   int
	)
	for _, t := range c.Targets() {
		if err := ctx.Err(); err != nil {
			failed = append(failed, t.Name+": "+err.Error())
			outs = append(outs, DBOutcome{Target: t.Name, Detail: err.Error()})
			continue
		}
		var detail string
		err := withDB(t, c.Open, func(db *sql.DB) error {
			var err error
			detail, err = fn(ctx, t, db)
			return err
		})
		switch {
		case errors.Is(err, ErrMissing):
			outs = append(outs, DBOutcome{Target: t.Name, OK: true, Skipped: true, Detail: "not present"})
		case err != nil:
			failed = append(failed, t.Name+": "+err.Error())
			outs = append(outs, DBOutcome{Target: t.Name, Detail: err.Error()})
		default:
			done++
			outs = append(outs, DBOutcome{Target: t.Name, OK: true, Detail: detail, WALAfter: fileSize(t.Path + "-wal")})
		}
	}
	res := Result{OK: len(failed) == 0, Details: outs}
	res.Summary = fmt.Sprintf("%s %d database(s)", verb, done)
	if len(failed) > 0 {
		res.Summary += fmt.Sprintf("; %d failed: %s", len(failed), strings.Join(failed, "; "))
	}
	return res
}

func fileSize(path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return st.Size()
}

// OptimizeTask is db_optimize: PRAGMA optimize and a WAL checkpoint on
// every database. PASSIVE never waits for readers or blocks writers; a WAL
// over the threshold gets a TRUNCATE checkpoint, which waits for readers
// up to the busy timeout and gives up (reported, not failed) if it cannot.
type OptimizeTask struct{ Care *DBCare }

func (t *OptimizeTask) Spec() Spec {
	return Spec{
		Name:        "db_optimize",
		Description: "PRAGMA optimize and WAL checkpoint (truncate when the WAL is large) on every database",
		Touches:     []string{"gateway.db", "search.db", "brain.db", "member brain.db", "shared.db", "vector db"},
		DryRun:      true, Every: 24 * time.Hour, Policy: PolicyOn,
	}
}

func (t *OptimizeTask) Run(ctx context.Context, dry bool) Result {
	limit := t.Care.WALTruncateBytes
	if limit <= 0 {
		limit = DefaultWALTruncateBytes
	}
	verb := "optimized"
	if dry {
		verb = "would optimize"
	}
	return t.Care.eachTarget(ctx, verb, func(ctx context.Context, tg DBTarget, db *sql.DB) (string, error) {
		wal := fileSize(tg.Path + "-wal")
		if dry {
			if wal > limit {
				return fmt.Sprintf("WAL %d bytes: would optimize and truncate the WAL", wal), nil
			}
			return fmt.Sprintf("WAL %d bytes: would optimize and checkpoint", wal), nil
		}
		if _, err := db.ExecContext(ctx, `PRAGMA optimize`); err != nil {
			return "", fmt.Errorf("optimize: %w", err)
		}
		mode := "PASSIVE"
		if wal > limit {
			mode = "TRUNCATE"
		}
		var busy, logPages, ckpt int
		if err := db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(`+mode+`)`).Scan(&busy, &logPages, &ckpt); err != nil {
			return "", fmt.Errorf("checkpoint: %w", err)
		}
		detail := fmt.Sprintf("optimized; %s checkpoint %d/%d pages", strings.ToLower(mode), ckpt, logPages)
		if busy != 0 {
			detail += " (readers active: WAL not fully checkpointed)"
		}
		return detail, nil
	})
}

// IntegrityTask is db_integrity: PRAGMA quick_check (or integrity_check
// when Full) on every database. It only reads.
type IntegrityTask struct {
	Care *DBCare
	Full bool
}

func (t *IntegrityTask) Spec() Spec {
	return Spec{
		Name:        "db_integrity",
		Description: "PRAGMA quick_check on every database (read-only)",
		Touches:     []string{"every database (read only)"},
		DryRun:      false, Every: 7 * 24 * time.Hour, Policy: PolicyOn,
	}
}

// maxIntegrityErrors bounds what one check returns.
const maxIntegrityErrors = 20

func (t *IntegrityTask) Run(ctx context.Context, _ bool) Result {
	pragma := "quick_check"
	if t.Full || t.Care.FullIntegrity {
		pragma = "integrity_check"
	}
	res := t.Care.eachTarget(ctx, "checked", func(ctx context.Context, _ DBTarget, db *sql.DB) (string, error) {
		rows, err := db.QueryContext(ctx, fmt.Sprintf(`PRAGMA %s(%d)`, pragma, maxIntegrityErrors))
		if err != nil {
			return "", err
		}
		defer rows.Close()
		var msgs []string
		for rows.Next() {
			var m string
			if err := rows.Scan(&m); err != nil {
				return "", err
			}
			msgs = append(msgs, m)
		}
		if err := rows.Err(); err != nil {
			return "", err
		}
		if len(msgs) == 1 && msgs[0] == "ok" {
			return pragma + ": ok", nil
		}
		return "", fmt.Errorf("%s: %s", pragma, strings.Join(msgs, "; "))
	})
	return res
}

// FTSOptimizeTask is fts5_merge (registered as fts_optimize): every FTS5
// table is merged into one segment in small steps ('merge' with a negative
// page budget), each its own short write, so a writer (a turn storing a
// message) waits at most one step instead of a whole 'optimize'.
type FTSOptimizeTask struct {
	Care *DBCare
	// StepPages is the work per step (0 = 256 pages); MaxSteps bounds one
	// table (0 = 4096).
	StepPages, MaxSteps int
}

func (t *FTSOptimizeTask) Spec() Spec {
	return Spec{
		Name:        "fts_optimize",
		Description: "Merge every FTS5 index into one segment, in small steps",
		Touches:     []string{"FTS5 indexes in gateway.db, search.db, shared.db and the others"},
		DryRun:      true, Every: 7 * 24 * time.Hour, Policy: PolicyOn,
	}
}

// FTSTables lists the FTS5 virtual tables of db.
func FTSTables(ctx context.Context, db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master
		WHERE type = 'table' AND lower(sql) LIKE 'create virtual table%using fts5%' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// quoteIdent quotes an SQLite identifier.
func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func (t *FTSOptimizeTask) Run(ctx context.Context, dry bool) Result {
	step, maxSteps := t.StepPages, t.MaxSteps
	if step <= 0 {
		step = 256
	}
	if maxSteps <= 0 {
		maxSteps = 4096
	}
	verb := "merged FTS5 indexes in"
	if dry {
		verb = "would merge FTS5 indexes in"
	}
	return t.Care.eachTarget(ctx, verb, func(ctx context.Context, _ DBTarget, db *sql.DB) (string, error) {
		tables, err := FTSTables(ctx, db)
		if err != nil {
			return "", err
		}
		if len(tables) == 0 {
			return "no FTS5 tables", nil
		}
		var parts []string
		for _, name := range tables {
			if dry {
				parts = append(parts, name)
				continue
			}
			steps, err := mergeFTS(ctx, db, name, step, maxSteps)
			if err != nil {
				return "", fmt.Errorf("%s: %w", name, err)
			}
			parts = append(parts, fmt.Sprintf("%s (%d steps)", name, steps))
		}
		return strings.Join(parts, ", "), nil
	})
}

// mergeFTS runs 'merge' steps on one connection until a step does no work
// (total_changes grows by at most the command row itself) or maxSteps.
func mergeFTS(ctx context.Context, db *sql.DB, table string, step, maxSteps int) (int, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	q := fmt.Sprintf(`INSERT INTO %s(%s, rank) VALUES('merge', ?)`, quoteIdent(table), quoteIdent(table))
	var before, after int64
	for i := 1; i <= maxSteps; i++ {
		if err := conn.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&before); err != nil {
			return i - 1, err
		}
		if _, err := conn.ExecContext(ctx, q, -step); err != nil {
			return i - 1, err
		}
		if err := conn.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&after); err != nil {
			return i, err
		}
		if after-before <= 1 {
			return i, nil
		}
	}
	return maxSteps, nil
}

// CareDSN is the DSN callers should open a target with: the file must
// exist (mode=rw never creates one), a busy timeout so a checkpoint or merge
// waits for the gateway's writers instead of failing, and nothing else:
// unlike the gateway's own DSN it never changes the journal mode.
func CareDSN(path string) string {
	return "file:" + path + "?mode=rw&_pragma=busy_timeout(5000)"
}

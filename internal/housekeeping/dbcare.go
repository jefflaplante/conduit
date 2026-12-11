package housekeeping

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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
	// "member_brain:m_alpha", ...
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
	// WALTruncateBytes: when the WAL holds more than this (frames × page
	// size, from the checkpoint's own answer, not the file's high-water
	// size) db_optimize tries a TRUNCATE checkpoint (0 =
	// DefaultWALTruncateBytes).
	WALTruncateBytes int64
	// FullIntegrity makes db_integrity run integrity_check instead of
	// quick_check (`run-task db_integrity --full`).
	FullIntegrity bool
	// IntegrityTimeout bounds the check of one database (0 =
	// DefaultIntegrityTimeout). A check cut off is reported as incomplete,
	// a warning, not as a failed check.
	IntegrityTimeout time.Duration
	// IncrementalPages bounds db_optimize's incremental vacuum of an
	// auto_vacuum=INCREMENTAL database (0 = DefaultIncrementalPages).
	IncrementalPages int64
}

// DefaultWALTruncateBytes is the WAL content above which db_optimize tries
// a TRUNCATE checkpoint.
const DefaultWALTruncateBytes = 64 << 20

// DefaultIntegrityTimeout bounds db_integrity on one database.
const DefaultIntegrityTimeout = 5 * time.Minute

// DBOutcome is one target's line in a task's details.
type DBOutcome struct {
	Target   string `json:"target"`
	OK       bool   `json:"ok"`
	Skipped  bool   `json:"skipped,omitempty"`
	Detail   string `json:"detail"`
	Warning  string `json:"warning,omitempty"`
	WALAfter int64  `json:"wal_bytes_after,omitempty"`
}

// targetFunc does a task's work on one database: a detail line, an
// optional warning (the task still succeeds), or an error (it fails).
type targetFunc func(context.Context, DBTarget, *sql.DB) (detail, warning string, err error)

// eachTarget runs fn on every target and folds the outcomes into a Result.
// A missing file is skipped, not a failure; a failure on one target does
// not stop the others.
//
// Members' databases never appear by id in the Result (it is recorded in
// housekeeping_runs and shown in the report): they fold into one
// MemberBrainsName outcome with counts, and their warnings and errors are
// named member_brains#<n> (the target's position among members), with the
// member's path and id scrubbed from the text.
func (c *DBCare) eachTarget(ctx context.Context, verb string, fn targetFunc) Result {
	return c.eachTargetErr(ctx, verb, fn, nil)
}

// eachTargetErr is eachTarget with classify applied to every error,
// including one from opening the database (SQLite reads the header there,
// so a damaged file can fail before fn runs).
func (c *DBCare) eachTargetErr(ctx context.Context, verb string, fn targetFunc, classify func(error) error) Result {
	var (
		outs     []DBOutcome
		failed   []string
		warnings []string
		done     int
		members  memberFold
	)
	for _, t := range c.Targets() {
		name, scrub := t.Name, func(s string) string { return s }
		member := t.Kind == KindMemberBrain
		if member {
			members.n++
			name = fmt.Sprintf("%s#%d", MemberBrainsName, members.n)
			scrub = memberScrubber(t)
		}
		var detail, warning string
		err := ctx.Err()
		if err == nil {
			err = withDB(t, c.Open, func(db *sql.DB) error {
				var err error
				detail, warning, err = fn(ctx, t, db)
				return err
			})
		}
		out := DBOutcome{Target: name}
		switch {
		case errors.Is(err, ErrMissing):
			out.OK, out.Skipped, out.Detail = true, true, "not present"
			members.skipped += boolInt(member)
		case err != nil:
			if classify != nil {
				err = classify(err)
			}
			msg := scrub(err.Error())
			failed = append(failed, name+": "+msg)
			out.Detail = msg
			members.failed += boolInt(member)
		default:
			done++
			if warning != "" {
				warning = scrub(warning)
				warnings = append(warnings, name+": "+warning)
				members.warned += boolInt(member)
			}
			out.OK, out.Detail, out.Warning, out.WALAfter = true, scrub(detail), warning, fileSize(t.Path+"-wal")
			members.ok++
		}
		if !member {
			outs = append(outs, out)
		}
	}
	if members.n > 0 {
		outs = append(outs, members.outcome())
	}
	res := Result{OK: len(failed) == 0, Details: outs, Warnings: warnings}
	res.Summary = fmt.Sprintf("%s %d database(s)", verb, done)
	if len(warnings) > 0 {
		res.Summary += fmt.Sprintf("; %d warning(s)", len(warnings))
	}
	if len(failed) > 0 {
		res.Summary += fmt.Sprintf("; %d failed: %s", len(failed), strings.Join(failed, "; "))
	}
	return res
}

// memberFold counts members' outcomes.
type memberFold struct{ n, ok, skipped, failed, warned int }

func (m memberFold) outcome() DBOutcome {
	return DBOutcome{
		Target: MemberBrainsName, OK: m.failed == 0, Skipped: m.skipped == m.n,
		Detail: fmt.Sprintf("%d member database(s): %d ok, %d not present, %d failed, %d with warnings", m.n, m.ok, m.skipped, m.failed, m.warned),
	}
}

// memberScrubber removes a member's path, directory and id from text that
// may quote them (SQLite and os errors name the file).
func memberScrubber(t DBTarget) func(string) string {
	var olds []string
	for _, s := range []string{t.Path, filepath.Dir(t.Path), t.Member, t.Name} {
		if s != "" && s != "." {
			olds = append(olds, s, "<member database>")
		}
	}
	r := strings.NewReplacer(olds...)
	return r.Replace
}

func fileSize(path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return st.Size()
}

// OptimizeTask is db_optimize: PRAGMA optimize and a WAL checkpoint on
// every database. The PASSIVE checkpoint never waits for readers and never
// blocks a writer. When it reports more WAL content than the threshold, a
// TRUNCATE checkpoint is tried with busy_timeout 0 on its own connection:
// it never holds the writer lock waiting for a reader. If a reader blocks
// it, the WAL stays as PASSIVE left it and the task warns.
type OptimizeTask struct{ Care *DBCare }

func (t *OptimizeTask) Spec() Spec {
	return Spec{
		Name:        "db_optimize",
		Description: "PRAGMA optimize, WAL checkpoint (truncate when the WAL holds a lot) and, where auto_vacuum is incremental, a bounded incremental vacuum on every database",
		Touches:     []string{"gateway.db", "search.db", "brain.db", "member brain.db", "shared.db", "vector db"},
		DryRun:      true, Every: 24 * time.Hour, Policy: PolicyOn,
	}
}

// WarnCheckpointBlocked starts the warning when a reader blocked TRUNCATE.
const WarnCheckpointBlocked = "WAL large, checkpoint blocked by a reader"

func (t *OptimizeTask) Run(ctx context.Context, dry bool) Result {
	limit := t.Care.WALTruncateBytes
	if limit <= 0 {
		limit = DefaultWALTruncateBytes
	}
	verb := "optimized"
	if dry {
		verb = "would optimize"
	}
	pages := t.Care.IncrementalPages
	if pages <= 0 {
		pages = DefaultIncrementalPages
	}
	return t.Care.eachTarget(ctx, verb, func(ctx context.Context, tg DBTarget, db *sql.DB) (string, string, error) {
		// An incremental vacuum that fails is a warning on this database;
		// optimize and the checkpoint still run.
		mode, freed, vacErr := incrementalVacuum(ctx, db, pages, dry)
		vac, vacWarn := "", ""
		if vacErr != nil {
			vacWarn = "incremental vacuum failed: " + vacErr.Error()
		} else if mode == "incremental" {
			vac = fmt.Sprintf("; incremental vacuum freed %d page(s)", freed)
			if dry {
				vac = fmt.Sprintf("; incremental vacuum would free %d page(s)", freed)
			}
		}
		if dry {
			return fmt.Sprintf("WAL file %d bytes: would optimize and checkpoint%s", fileSize(tg.Path+"-wal"), vac), vacWarn, nil
		}
		if _, err := db.ExecContext(ctx, `PRAGMA optimize`); err != nil {
			return "", "", fmt.Errorf("optimize: %w", err)
		}
		detail, warning, err := checkpoint(ctx, db, limit)
		switch {
		case warning == "":
			warning = vacWarn
		case vacWarn != "":
			warning += "; " + vacWarn
		}
		return detail + vac, warning, err
	})
}

// checkpoint runs PASSIVE, then TRUNCATE without waiting when the WAL holds
// more than limit bytes. Both run on one connection taken from the pool;
// its busy timeout is set to 0 for TRUNCATE and put back before the
// connection returns (or the connection is discarded).
func checkpoint(ctx context.Context, db *sql.DB, limit int64) (detail, warning string, err error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return "", "", err
	}
	defer conn.Close()
	var busy, logFrames, done, pageSize int64
	if err := conn.QueryRowContext(ctx, `PRAGMA wal_checkpoint(PASSIVE)`).Scan(&busy, &logFrames, &done); err != nil {
		return "", "", fmt.Errorf("checkpoint: %w", err)
	}
	if err := conn.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil {
		return "", "", err
	}
	content := logFrames * pageSize
	detail = fmt.Sprintf("optimized; passive checkpoint %d/%d frames", done, logFrames)
	if logFrames < 0 || content <= limit {
		return detail, "", nil
	}
	var prev int64
	if err := conn.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&prev); err != nil {
		return "", "", err
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA busy_timeout = 0`); err != nil {
		return "", "", err
	}
	defer func() {
		if _, rerr := conn.ExecContext(context.Background(), fmt.Sprintf(`PRAGMA busy_timeout = %d`, prev)); rerr != nil {
			// Never hand a connection without a busy timeout back to the pool.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	var tbusy, tlog, tdone int64
	terr := conn.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&tbusy, &tlog, &tdone)
	switch {
	case terr != nil && !isBusy(terr):
		return "", "", fmt.Errorf("truncate checkpoint: %w", terr)
	case terr != nil || tbusy != 0:
		return detail, fmt.Sprintf("%s (%s in the WAL)", WarnCheckpointBlocked, HumanBytes(content)), nil
	}
	return detail + fmt.Sprintf("; WAL truncated (held %s)", HumanBytes(content)), "", nil
}

// isBusy reports whether err is SQLite's busy or locked.
func isBusy(err error) bool {
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "busy") || strings.Contains(s, "locked")
}

// IntegrityTask is db_integrity: PRAGMA quick_check (or integrity_check
// when Full) on every database, each under IntegrityTimeout. It only
// reads. A database that fails the check fails the task (critical); one
// whose check did not finish in time is a warning ("incomplete").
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

// IntegrityFailedMark is in the summary of a db_integrity run that found
// a database not ok: the report's critical warning keys on it.
const IntegrityFailedMark = "integrity check failed"

func (t *IntegrityTask) Run(ctx context.Context, _ bool) Result {
	pragma := "quick_check"
	if t.Full || t.Care.FullIntegrity {
		pragma = "integrity_check"
	}
	timeout := t.Care.IntegrityTimeout
	if timeout <= 0 {
		timeout = DefaultIntegrityTimeout
	}
	corrupt := false
	// SQLite refusing a file as damaged (on open or during the check) is a
	// failed check, not an access problem.
	classify := func(err error) error {
		if !IsCorrupt(err) || strings.Contains(err.Error(), IntegrityFailedMark) {
			return err
		}
		corrupt = true
		return fmt.Errorf("%s: %s: %w", IntegrityFailedMark, pragma, err)
	}
	res := t.Care.eachTargetErr(ctx, "checked", func(ctx context.Context, _ DBTarget, db *sql.DB) (string, string, error) {
		dbCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		msgs, err := integrityRows(dbCtx, db, pragma)
		switch {
		case err != nil && dbCtx.Err() != nil && ctx.Err() == nil:
			return pragma + ": incomplete", fmt.Sprintf("integrity check incomplete (timed out after %v)", timeout), nil
		case err != nil:
			return "", "", err
		case len(msgs) == 1 && msgs[0] == "ok":
			return pragma + ": ok", "", nil
		}
		corrupt = true
		return "", "", fmt.Errorf("%s: %s: %s", IntegrityFailedMark, pragma, strings.Join(msgs, "; "))
	}, classify)
	if corrupt {
		res.Summary = IntegrityFailedMark + "; " + res.Summary
	}
	return res
}

// IsCorrupt reports whether err is SQLite saying the file is damaged
// (SQLITE_CORRUPT, "database disk image is malformed") or not a database
// at all (SQLITE_NOTADB). Open, permission and timeout errors are not.
func IsCorrupt(err error) bool {
	s := strings.ToLower(err.Error())
	for _, m := range []string{"malformed", "not a database", "sqlite_corrupt", "sqlite_notadb"} {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

func integrityRows(ctx context.Context, db *sql.DB, pragma string) ([]string, error) {
	rows, err := db.QueryContext(ctx, fmt.Sprintf(`PRAGMA %s(%d)`, pragma, maxIntegrityErrors))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var msgs []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}

// FTSOptimizeTask is fts_optimize: every FTS5 table is merged into one
// segment in small steps ('merge' with a negative page budget), each its
// own short write, so a writer (a turn storing a message) waits at most one
// step instead of a whole 'optimize'.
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
	return t.Care.eachTarget(ctx, verb, func(ctx context.Context, _ DBTarget, db *sql.DB) (string, string, error) {
		tables, err := FTSTables(ctx, db)
		if err != nil {
			return "", "", err
		}
		if len(tables) == 0 {
			return "no FTS5 tables", "", nil
		}
		var parts []string
		for _, name := range tables {
			if dry {
				parts = append(parts, name)
				continue
			}
			steps, err := mergeFTS(ctx, db, name, step, maxSteps)
			if err != nil {
				return "", "", fmt.Errorf("%s: %w", name, err)
			}
			parts = append(parts, fmt.Sprintf("%s (%d steps)", name, steps))
		}
		return strings.Join(parts, ", "), "", nil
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
// waits for the gateway's writers instead of failing, and secure_delete on,
// so pages a merge frees are zeroed (shared.db keeps deleted household text
// out of free pages this way; the gateway's own connections to it set the
// same). Unlike the gateway's own DSN it never changes the journal mode.
func CareDSN(path string) string {
	return "file:" + EscapeURIPath(path) + "?mode=rw&_pragma=busy_timeout(5000)&_pragma=secure_delete(1)"
}

// LeaseDSN opens gateway.db for the lease alone: a short busy timeout, so a
// renewal fails fast (and is retried) instead of queuing behind this
// process's own long write (a VACUUM).
func LeaseDSN(path string) string {
	return "file:" + EscapeURIPath(path) + "?mode=rw&_pragma=busy_timeout(1000)&_pragma=secure_delete(1)"
}

// EscapeURIPath escapes the characters that end or change an SQLite URI
// path: '%' (escape), '?' (query) and '#' (fragment).
func EscapeURIPath(path string) string {
	r := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23")
	return r.Replace(path)
}

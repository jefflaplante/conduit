package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"time"

	"conduit/internal/maintenance"
	"conduit/internal/searchdb"
	"conduit/internal/sessions"
	"conduit/internal/threads"
)

// threadRetentionTask is `conduit maintenance` task thread_retention, the
// same bounded routine (threads.Pruner) the gateway runs. The gateway's
// own run is the deleter: by default this task only plans (one line per
// due thread with what would happen, why, and the earliest deletion
// time). It deletes only when all of these hold:
//   - `--offline` is given explicitly (the nightly maintenance timer never
//     passes it), so a stale in-memory index in a running gateway the CLI
//     cannot see (a container) cannot be raced;
//   - not --dry-run, no gateway pidfile naming a live process, not the
//     agent's shell (CONDUIT_TOOL_SHELL);
//   - threads.deletion allows it and the gateway's trusted clock (read
//     only: the CLI never advances it) shows no anomaly.
//
// It then writes verbatim memos only (never a summary: no model calls from
// the CLI), deletes due threads whose memo covers them past the grace
// recorded by the gateway, retries pending search purges and sweeps
// search.db rows of sessions that no longer exist. The delete
// transaction's own checks are its safety; a running turn cannot be seen.
type threadRetentionTask struct {
	db       *sql.DB
	searchDB func() *sql.DB // opened on first use; may return nil
	// searchExpected reports whether a search index is configured or
	// present: then a missing index fails the purge (it is retried).
	searchExpected func() bool
	policy         threads.RetentionPolicy
	mode           string // threads.deletion
	wall           func() time.Time
	dryRun         bool
	offline        bool
	running        func() bool
	agent          func() string // why this looks like the agent's shell ("" if not)
	audit          func(ev map[string]any)
}

func (t *threadRetentionTask) Name() string { return "thread_retention" }
func (t *threadRetentionTask) Description() string {
	return "Plan archived-thread retention (deletes only with --offline and the gateway stopped)"
}
func (t *threadRetentionTask) ShouldRun() bool     { return true }
func (t *threadRetentionTask) NextRun() time.Time  { return time.Time{} }
func (t *threadRetentionTask) IsDestructive() bool { return t.offline && !t.dryRun }

// ThreadRetentionReport is the task's Details.
type ThreadRetentionReport struct {
	threads.Report
	DryRun        bool   `json:"dry_run"`
	Note          string `json:"note,omitempty"`
	OrphansPurged int    `json:"orphan_sessions_purged"`
}

func (t *threadRetentionTask) Execute(ctx context.Context) maintenance.TaskResult {
	var n int
	if err := t.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'thread_memos'`).Scan(&n); err != nil || n == 0 {
		return maintenance.TaskResult{Success: true, Message: "No thread registry in this database."}
	}
	rep := &ThreadRetentionReport{DryRun: t.dryRun}
	switch {
	case t.dryRun:
	case t.agent != nil && t.agent() != "":
		rep.DryRun = true
		rep.Note = "refused (" + t.agent() + "): deleting threads is the owner's step; this run only plans"
	case !t.offline:
		rep.DryRun = true
		rep.Note = "plan only: the gateway deletes due threads itself; pass --offline (gateway stopped) to delete from here"
	case t.running != nil && t.running():
		rep.DryRun = true
		rep.Note = "the gateway is running and deletes due threads itself; this run only plans"
	}
	search := func() *sql.DB {
		if t.searchDB == nil {
			return nil
		}
		return t.searchDB()
	}
	store := threads.NewStore(t.db)
	clock := &threads.TrustedClock{Store: store, Wall: t.wall, ReadOnly: true}
	if clock.Wall == nil {
		clock.Wall = time.Now
	}
	p := &threads.Pruner{
		Store:  store,
		Clock:  clock,
		Mode:   t.mode,
		DryRun: rep.DryRun,
		Days: func(principalID string, chosen *int) int {
			return threadDaysFor(t.policy, principalID, chosen)
		},
		DeleteSession: func(ctx context.Context, tx *sql.Tx, key string) error {
			tables, err := sessions.DetectDependentTables(ctx, tx)
			if err != nil {
				return err
			}
			return sessions.DeleteSessionWithSurfaceTx(ctx, tx, key, tables)
		},
		Purge: func(ctx context.Context, key string) error {
			sdb := search()
			if sdb == nil {
				if t.searchExpected != nil && t.searchExpected() {
					return errors.New("the search index is configured but could not be opened")
				}
				return nil
			}
			_, err := searchdb.PurgeSessionMessages(ctx, sdb, []string{key})
			return err
		},
		Audit: t.audit,
	}
	r, err := p.Run(ctx)
	rep.Report = r
	if err != nil {
		return maintenance.TaskResult{Success: false, Error: err, Details: rep, Message: "Retention run failed."}
	}
	if !rep.DryRun {
		rep.OrphansPurged, err = purgeSearchOrphans(ctx, t.db, search())
		if err != nil {
			return maintenance.TaskResult{Success: false, Error: err, Details: rep, Message: "Search orphan sweep failed."}
		}
	}
	msg := fmt.Sprintf("%d archived thread(s) past retention, %d deleted.", r.Due, r.Deleted)
	if rep.DryRun {
		msg = fmt.Sprintf("%d archived thread(s) past retention (plan only, nothing deleted).", r.Due)
	}
	if r.Clock != "" {
		msg += " Clock: " + r.Clock + " (deletion suspended; see `conduit thread retention status`)."
	}
	return maintenance.TaskResult{Success: true, Details: rep, Message: msg}
}

// purgeSearchOrphans removes search.db message rows whose session no
// longer exists in gateway.db (a purge that never ran or was lost).
func purgeSearchOrphans(ctx context.Context, db, searchDB *sql.DB) (int, error) {
	keys, err := searchdb.SessionKeys(ctx, searchDB)
	if err != nil || len(keys) == 0 {
		return 0, err
	}
	var gone []string
	for _, k := range keys {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE key = ?`, k).Scan(&n); err != nil {
			return 0, err
		}
		if n == 0 {
			gone = append(gone, k)
		}
	}
	if len(gone) == 0 {
		return 0, nil
	}
	if _, err := searchdb.PurgeSessionMessages(ctx, searchDB, gone); err != nil {
		return 0, err
	}
	return len(gone), nil
}

// printThreadRetention prints the plan or the run, one line per due
// thread (principal/id, what happened and why; never titles).
func printThreadRetention(out io.Writer, rep *ThreadRetentionReport) {
	if rep.Note != "" {
		fmt.Fprintf(out, "Note: %s.\n", rep.Note)
	}
	if rep.OrphansPurged > 0 {
		fmt.Fprintf(out, "Search rows of %d session(s) that no longer exist were purged.\n", rep.OrphansPurged)
	}
	for _, it := range rep.Items {
		line := fmt.Sprintf("  %s/%s: %s", it.Principal, it.ThreadID, it.Action)
		if it.Reason != "" {
			line += " (" + it.Reason + ")"
		}
		if it.Action != threads.ActDeleted && !it.DeleteAfter.IsZero() {
			line += ", not before " + it.DeleteAfter.UTC().Format(time.RFC3339)
		}
		fmt.Fprintln(out, line)
	}
}

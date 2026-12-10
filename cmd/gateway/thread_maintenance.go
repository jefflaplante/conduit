package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"time"

	"conduit/internal/maintenance"
	"conduit/internal/searchdb"
	"conduit/internal/sessions"
	"conduit/internal/threads"
)

// threadRetentionTask is `conduit maintenance` task thread_retention, the
// same bounded routine (threads.Pruner) the gateway runs at start and
// daily. An archived thread past its retention is deleted only once a
// memo of it is committed (owner decision 8).
//
// The CLI writes no memos (it has no model calls under a principal's
// budget and does not know about running turns or approvals), so:
//   - --dry-run, or any run while the gateway is running, only plans: each
//     due thread with what would happen and why (ids only);
//   - a real run with the gateway stopped deletes the due threads whose
//     ready memo still covers them and that are past the 24-hour grace,
//     exactly as the gateway would, and leaves every other one for the
//     gateway's next run; it then sweeps search.db rows of sessions that
//     no longer exist. In a container where the CLI cannot see the
//     gateway's process, the delete transaction's own checks (archived,
//     not kept, not Main, due under the current setting, grace, memo
//     coverage) are the only safety: a running turn cannot be seen.
//   - in the agent's shell (CONDUIT_TOOL_SHELL) it only plans.
type threadRetentionTask struct {
	db       *sql.DB
	searchDB func() *sql.DB // opened on first use; may return nil
	policy   threads.RetentionPolicy
	now      func() time.Time
	dryRun   bool
	running  func() bool
	agent    func() string // why this looks like the agent's shell ("" if not)
	audit    func(ev map[string]any)
}

func (t *threadRetentionTask) Name() string { return "thread_retention" }
func (t *threadRetentionTask) Description() string {
	return "Delete archived threads past their retention whose memo is written (plan with --dry-run)"
}
func (t *threadRetentionTask) ShouldRun() bool     { return true }
func (t *threadRetentionTask) NextRun() time.Time  { return time.Time{} }
func (t *threadRetentionTask) IsDestructive() bool { return true }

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
	p := &threads.Pruner{
		Store:  threads.NewStore(t.db),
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
			_, err := searchdb.PurgeSessionMessages(ctx, search(), []string{key})
			return err
		},
		Audit: t.audit,
		Now:   t.now,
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
	switch {
	case r.Skipped != "":
		msg = "Run skipped: " + r.Skipped + " (see docs/rich-client.md, Threads)."
	case rep.DryRun:
		msg = fmt.Sprintf("%d archived thread(s) past retention (plan only, nothing deleted).", r.Due)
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

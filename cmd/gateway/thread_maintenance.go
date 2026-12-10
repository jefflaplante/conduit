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
//     ready memo still covers them, exactly as the gateway would, and
//     leaves every other one for the gateway's next run.
type threadRetentionTask struct {
	db       *sql.DB
	searchDB func() *sql.DB // opened on the first deletion; may return nil
	policy   threads.RetentionPolicy
	now      func() time.Time
	dryRun   bool
	running  func() bool
	audit    func(threadDeletion)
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
	DryRun bool   `json:"dry_run"`
	Note   string `json:"note,omitempty"`
}

func (t *threadRetentionTask) Execute(ctx context.Context) maintenance.TaskResult {
	var n int
	if err := t.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'thread_memos'`).Scan(&n); err != nil || n == 0 {
		return maintenance.TaskResult{Success: true, Message: "No thread registry in this database."}
	}
	rep := &ThreadRetentionReport{DryRun: t.dryRun}
	if !t.dryRun && t.running != nil && t.running() {
		rep.DryRun = true
		rep.Note = "the gateway is running and deletes due threads itself; this run only plans"
	}
	store := threads.NewStore(t.db)
	var searchDB *sql.DB
	p := &threads.Pruner{
		Store:  store,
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
		Deleted: func(th threads.Thread, _ int64) {
			if t.audit != nil {
				t.audit(threadDeletion{ID: th.ID, Principal: th.Principal, SessionKey: th.SessionKey})
			}
			if searchDB == nil && t.searchDB != nil {
				searchDB = t.searchDB()
			}
			if searchDB != nil {
				_, _ = searchdb.PurgeSessionMessages(ctx, searchDB, []string{th.SessionKey})
			}
		},
		Now: t.now,
	}
	r, err := p.Run(ctx)
	rep.Report = r
	if err != nil {
		return maintenance.TaskResult{Success: false, Error: err, Details: rep, Message: "Retention run failed."}
	}
	msg := fmt.Sprintf("%d archived thread(s) past retention, %d deleted.", r.Due, r.Deleted)
	if rep.DryRun {
		msg = fmt.Sprintf("%d archived thread(s) past retention (plan only, nothing deleted).", r.Due)
	}
	return maintenance.TaskResult{Success: true, Details: rep, Message: msg}
}

// printThreadRetention prints the plan or the run, one line per due
// thread (principal/id, what happened and why; never titles).
func printThreadRetention(out io.Writer, rep *ThreadRetentionReport) {
	if rep.Note != "" {
		fmt.Fprintf(out, "Note: %s.\n", rep.Note)
	}
	for _, it := range rep.Items {
		if it.Reason != "" {
			fmt.Fprintf(out, "  %s/%s: %s (%s)\n", it.Principal, it.ThreadID, it.Action, it.Reason)
		} else {
			fmt.Fprintf(out, "  %s/%s: %s\n", it.Principal, it.ThreadID, it.Action)
		}
	}
}

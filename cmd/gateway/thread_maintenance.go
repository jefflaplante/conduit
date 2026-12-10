package main

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"conduit/internal/maintenance"
	"conduit/internal/threads"
)

// threadRetentionTask is `conduit maintenance` task thread_retention: it
// lists archived threads past their retention. It deletes nothing: a
// thread is deleted only once a summary memo of it exists (owner decision
// 8), which this version does not write, so every due thread is reported
// as waiting for its summary. It is therefore not destructive and behaves
// the same with and without --dry-run.
type threadRetentionTask struct {
	db     *sql.DB
	policy threads.RetentionPolicy
	now    func() time.Time
}

func (t *threadRetentionTask) Name() string { return "thread_retention" }
func (t *threadRetentionTask) Description() string {
	return "Report archived threads past their retention (kept until a summary exists)"
}
func (t *threadRetentionTask) ShouldRun() bool     { return true }
func (t *threadRetentionTask) NextRun() time.Time  { return time.Time{} }
func (t *threadRetentionTask) IsDestructive() bool { return false }

// ThreadRetentionReport is the task's Details.
type ThreadRetentionReport struct {
	Due               int      `json:"due"`
	WaitingForSummary int      `json:"waiting_for_summary"`
	Deleted           int      `json:"deleted"`
	Threads           []string `json:"threads,omitempty"` // principal/id, never titles
}

func (t *threadRetentionTask) Execute(ctx context.Context) maintenance.TaskResult {
	var n int
	if err := t.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'threads'`).Scan(&n); err != nil || n == 0 {
		return maintenance.TaskResult{Success: true, Message: "No thread registry in this database."}
	}
	store := threads.NewStore(t.db)
	plan, err := store.RetentionPlan(ctx, t.now(), func(p string, chosen *int) int {
		return threadDaysFor(t.policy, p, chosen)
	})
	if err != nil {
		return maintenance.TaskResult{Success: false, Error: err, Message: "Retention check failed."}
	}
	rep := &ThreadRetentionReport{Due: len(plan), WaitingForSummary: len(plan)}
	for _, c := range plan {
		rep.Threads = append(rep.Threads, c.Thread.Principal+"/"+c.Thread.ID)
	}
	return maintenance.TaskResult{
		Success: true, Details: rep,
		Message: fmt.Sprintf("%d archived thread(s) past retention; all kept until a summary memo exists (none deleted).", len(plan)),
	}
}

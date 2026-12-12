package gateway

import (
	"context"
	"fmt"
	"strings"
	"time"

	"conduit/internal/database"
	"conduit/internal/hoststat"
	"conduit/internal/housekeeping"
	"conduit/internal/maintenance"
)

// The "list_actions" check of GET /api/status (status_api.go), present
// when the row action queue exists (list_actions.go):
//
//   - crit: an action failed and its row still shows it, or the worker has
//     stopped making passes over the queue;
//   - warn: the oldest waiting action has waited longer than
//     itemQueuedWarnAge;
//   - ok otherwise.
//
// The detail carries counts and ages only, never a tile, row or action.

const (
	// itemQueuedWarnAge is how long an action may wait before the check
	// warns. Far above the undo window and a handler's retries.
	itemQueuedWarnAge = 10 * time.Minute
	// itemStalledAfter is how long without a pass means the worker has
	// stalled: it makes one at least every itemIdleWait, and one pass may
	// take as long as its handlers do.
	itemStalledAfter = 3*itemIdleWait + itemChainTimeout
	// itemRetentionDays is how long a finished entry is kept.
	itemRetentionDays = 7
)

// itemCounts is what the check reads of the queue.
type itemCounts struct {
	waiting, failed int
	oldestWaiting   time.Time
	// forAgent waits for the agent (not in waiting); agentDue is the
	// earliest deadline among those not yet handed over.
	forAgent int
	agentDue time.Time
}

func (q *itemQueue) counts() (itemCounts, error) {
	var c itemCounts
	db, err := q.handle()
	if err != nil {
		return c, err
	}
	var oldest, due *string
	err = db.QueryRow(`SELECT
		COALESCE(SUM(state IN ('queued', 'claimed') AND tier != 'agent'), 0),
		COALESCE(SUM(state = 'failed' AND settled = 0), 0),
		MIN(CASE WHEN state IN ('queued', 'claimed') AND tier != 'agent' THEN enqueued_at END),
		COALESCE(SUM(state IN ('queued', 'claimed') AND tier = 'agent'), 0),
		MIN(CASE WHEN state = 'queued' AND tier = 'agent' THEN not_before END)
		FROM surface_item_actions`).Scan(&c.waiting, &c.failed, &oldest, &c.forAgent, &due)
	if err != nil {
		return c, err
	}
	if due != nil {
		c.agentDue, _ = database.ParseStoredTime(*due)
	}
	if oldest != nil {
		c.oldestWaiting, _ = database.ParseStoredTime(*oldest)
	}
	return c, nil
}

// itemActionsCheck is the check, or false when there is no queue.
func (g *Gateway) itemActionsCheck(now time.Time) (hoststat.Check, bool) {
	ia := &g.itemActions
	if ia.q == nil {
		return hoststat.Check{}, false
	}
	c := hoststat.Check{Name: "list_actions", State: hoststat.OK}
	counts, err := ia.q.counts()
	if err != nil {
		c.State, c.Detail = hoststat.Crit, "the queue cannot be read"
		return c, true
	}
	var crit, warn []string
	if counts.failed > 0 {
		crit = append(crit, fmt.Sprintf("%d failed", counts.failed))
	}
	ia.mu.Lock()
	running := ia.cancel != nil
	started := ia.startedAt
	ia.mu.Unlock()
	if running {
		last := time.Unix(0, ia.lastPass.Load())
		if ia.lastPass.Load() == 0 {
			last = started
		}
		if now.Sub(last) > itemStalledAfter {
			crit = append(crit, fmt.Sprintf("worker stalled (no pass for %s)", now.Sub(last).Round(time.Second)))
		}
	}
	if !counts.oldestWaiting.IsZero() && now.Sub(counts.oldestWaiting) > itemQueuedWarnAge {
		warn = append(warn, fmt.Sprintf("oldest waiting for %s", now.Sub(counts.oldestWaiting).Round(time.Second)))
	}
	if !counts.agentDue.IsZero() && now.Sub(counts.agentDue) > itemAgentOverdue {
		warn = append(warn, fmt.Sprintf("agent overdue by %s", now.Sub(counts.agentDue).Round(time.Second)))
	}
	parts := append(crit, warn...)
	switch {
	case len(crit) > 0:
		c.State = hoststat.Crit
	case len(warn) > 0:
		c.State = hoststat.Warn
	}
	parts = append(parts, fmt.Sprintf("%d waiting", counts.waiting))
	if counts.forAgent > 0 {
		parts = append(parts, fmt.Sprintf("%d waiting for the agent", counts.forAgent))
	}
	c.Detail = strings.Join(parts, "; ")
	return c, true
}

// sweepListActions is the list_actions_retention task: finished row
// actions (done, failed, cancelled) older than itemRetentionDays are
// deleted. Waiting entries have no finish time and are never eligible.
func (g *Gateway) sweepListActions(ctx context.Context, dryRun bool) housekeeping.Result {
	ia := &g.itemActions
	if ia.q == nil {
		return housekeeping.Result{OK: true, Summary: "list row actions are off"}
	}
	db, err := ia.q.handle()
	if err != nil {
		return housekeeping.Result{OK: false, Summary: err.Error(), Err: err}
	}
	t := &housekeeping.TableRetention{
		DB: db, Table: "surface_item_actions", IDColumn: "rowid", TimeColumn: "finished_at",
		Kind: "surface_item_action", Days: itemRetentionDays, Parse: database.ParseStoredTime,
	}
	t.S.Name = maintenance.TaskListActionsRetention
	return t.Run(ctx, dryRun)
}

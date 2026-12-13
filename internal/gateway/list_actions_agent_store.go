package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"conduit/internal/database"
	"conduit/internal/surface"
)

// Row actions the agent handles (tier agent) in the queue. They wait in
// surface_item_actions like the others, but the worker never runs them:
// they are handed to the agent in one turn per tile (list_actions_agent.go)
// and end when the agent resolves them.
//
// For such an entry not_before is its deadline: the undo window plus what
// its urgency allows. A tile's turn takes everything of the tile that is
// past the undo window, whatever its own deadline.

const itemTierAgent = "agent"

// itemAgentUnhandled is the reason on a row whose action the agent was
// handed itemMaxAttempts times and never resolved.
const itemAgentUnhandled = "The agent did not handle it"

// maxItemAgentReason bounds the reason the agent gives for a failure.
const maxItemAgentReason = 120

type itemAgentBinding struct {
	Urgency string `json:"urgency"`
}

func (e itemEntry) urgency() string {
	var b itemAgentBinding
	_ = json.Unmarshal([]byte(e.Binding), &b)
	if b.Urgency == "" {
		return surface.ListUrgencySoon
	}
	return b.Urgency
}

// agentDeadlines returns, for every tile with an entry waiting for the
// agent, the earliest deadline among them.
func (q *itemQueue) agentDeadlines() (map[string]time.Time, error) {
	waiting, err := q.query(`WHERE tier = 'agent' AND state = 'queued'`)
	if err != nil {
		return nil, err
	}
	out := map[string]time.Time{}
	for _, e := range waiting {
		if at, ok := out[e.WidgetID]; !ok || e.NotBefore.Before(at) {
			out[e.WidgetID] = e.NotBefore
		}
	}
	return out, nil
}

// claimAgentBatch claims every entry of the tile that waits for the agent
// and was queued at or before cutoff (so its undo window is over), oldest
// first. Each counts one attempt.
func (q *itemQueue) claimAgentBatch(widgetID string, cutoff time.Time) ([]itemEntry, error) {
	db, err := q.handle()
	if err != nil {
		return nil, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	waiting, err := q.query(`WHERE tier = 'agent' AND state = 'queued' AND widget_id = ?`, widgetID)
	if err != nil {
		return nil, err
	}
	now := q.now()
	var batch []itemEntry
	for _, e := range waiting {
		if e.EnqueuedAt.After(cutoff) {
			continue
		}
		if _, err := db.Exec(`UPDATE surface_item_actions
			SET state = 'claimed', claimed_at = ?, lease_until = ?, attempts = attempts + 1
			WHERE op_id = ? AND state = 'queued'`,
			database.FormatStoredTime(now), database.FormatStoredTime(now.Add(itemLease)), e.OpID); err != nil {
			return batch, err
		}
		e.State = surface.ItemClaimed
		e.Attempts++
		batch = append(batch, e)
	}
	return batch, nil
}

var errNotAgentAction = errors.New("that action is not one the agent handles")

// resolveAgent ends an entry that waits for the agent, as done or failed.
// It returns the entry as it stands afterwards (nil: no such op) and
// whether this call ended it.
func (q *itemQueue) resolveAgent(opID, state, reason string) (*itemEntry, bool, error) {
	db, err := q.handle()
	if err != nil {
		return nil, false, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	e, err := q.get(opID)
	if err != nil || e == nil {
		return nil, false, err
	}
	if e.Tier != itemTierAgent {
		return e, false, errNotAgentAction
	}
	settled := 0
	if state == surface.ItemDone && e.settledWhenDone() {
		settled = 1
	}
	res, err := db.Exec(`UPDATE surface_item_actions
		SET state = ?, finished_at = ?, lease_until = NULL, error = ?, settled = MAX(settled, ?)
		WHERE op_id = ? AND tier = 'agent' AND state IN ('queued', 'claimed')`,
		state, database.FormatStoredTime(q.now()), reason, settled, opID)
	if err != nil {
		return nil, false, err
	}
	n, _ := res.RowsAffected()
	e, err = q.get(opID)
	return e, n > 0, err
}

// hasten makes everything of the tile that waits for the agent due now.
func (q *itemQueue) hasten(widgetID string) (int64, error) {
	db, err := q.handle()
	if err != nil {
		return 0, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	now := database.FormatStoredTime(q.now())
	res, err := db.Exec(`UPDATE surface_item_actions SET not_before = ?
		WHERE tier = 'agent' AND state = 'queued' AND widget_id = ? AND not_before > ?`, now, widgetID, now)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// cleanAgentReason is the agent's reason as a row shows it: one line,
// bounded.
func cleanAgentReason(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxItemAgentReason {
		s = string(r[:maxItemAgentReason-1]) + "…"
	}
	if s == "" {
		return itemFailedReason
	}
	return s
}

// cleanAgentNote is what the agent said it did, as a row shows it: one
// line, bounded, and empty when it said nothing.
func cleanAgentNote(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	return cleanAgentReason(s)
}

// itemResolver is the agent's side of the queue (surface.ItemActionResolver).
type itemResolver struct{ g *Gateway }

func (r itemResolver) PendingItemActions(widgetID string) ([]surface.PendingItemAction, error) {
	q := r.g.itemActions.q
	if q == nil {
		return nil, errNoItemDB
	}
	where, args := `WHERE tier = 'agent' AND state IN ('queued', 'claimed')`, []any{}
	if widgetID != "" {
		where += ` AND widget_id = ?`
		args = append(args, widgetID)
	}
	entries, err := q.query(where, args...)
	if err != nil {
		return nil, err
	}
	out := make([]surface.PendingItemAction, 0, len(entries))
	for _, e := range entries {
		out = append(out, pendingOf(e))
	}
	return out, nil
}

func pendingOf(e itemEntry) surface.PendingItemAction {
	return surface.PendingItemAction{
		OpID: e.OpID, WidgetID: e.WidgetID, NodeID: e.NodeID, ItemID: e.ItemID, Ref: e.Ref,
		Action: e.Action, Effect: e.Effect, Urgency: e.urgency(),
		At: e.EnqueuedAt.UTC().Format(time.RFC3339), Attempts: e.Attempts,
	}
}

func (r itemResolver) ResolveItemAction(opID string, done bool, reason string) (string, error) {
	g := r.g
	q := g.itemActions.q
	if q == nil || g.surface == nil {
		return "", errNoItemDB
	}
	known, err := q.get(opID)
	switch {
	case err != nil:
		return "", err
	case known == nil:
		return "", fmt.Errorf("no row action has op_id %q", opID)
	case known.Tier != itemTierAgent:
		return "", errNotAgentAction
	}
	state, text := surface.ItemFailed, cleanAgentReason(reason)
	if done {
		state, text = surface.ItemDone, cleanAgentNote(reason)
		if known.State == surface.ItemQueued || known.State == surface.ItemClaimed {
			// As the worker does for the other tiers: the effect goes
			// into the stored tile before the entry is marked.
			if err := g.surface.CommitHomeListItem(known.WidgetID, known.NodeID, known.ItemID, known.Effect, known.Flags); err != nil {
				return "", fmt.Errorf("the effect could not be written to the tile: %w", err)
			}
		}
	}
	e, ended, err := q.resolveAgent(opID, state, text)
	if err != nil {
		return "", err
	}
	if e == nil {
		return "", fmt.Errorf("no row action has op_id %q", opID)
	}
	if !ended {
		if e.State == surface.ItemCancelled {
			return "already cancelled (the owner took it back)", nil
		}
		return "already " + e.State, nil
	}
	g.logger.Info("list row action resolved by the agent", "component", "surface",
		"op_id", e.OpID, "widget_id", e.WidgetID, "item_id", e.ItemID, "action", e.Action, "state", state)
	g.emitItemState(e.key(), done && (e.Effect == "remove" || e.Effect == "set"))
	g.itemActions.nudge()
	return state, nil
}

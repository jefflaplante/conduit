package gateway

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"conduit/internal/policy"
	"conduit/internal/protocol"
	"conduit/internal/ratelimit"
	"conduit/internal/surface"
)

// Row actions on the lists of the owner's home tiles. The user swipes a
// row (or picks the action from its menu or sheet) and the client sends
// surface_item_action. No agent turn is involved:
//
//   - the frame is checked at the door and answered with
//     surface_item_result: queued, or refused with a code and nothing kept;
//   - an accepted action is a row of surface_item_actions
//     (list_actions_store.go). It waits out its undo window, during which
//     surface_item_undo takes it back, and then the worker
//     (list_actions_worker.go) runs it, one entry of a tile at a time, in
//     the order they were queued;
//   - how the row looks meanwhile is the gateway's to say, not the
//     client's: every home tile goes out with the overlay of its rows
//     (item_states), and a change to one row goes out as the small home op
//     item.state. The agent can put the list again from its source and a
//     row the user swiped away stays away.
//
// An action is handled by the gateway alone, in one of three ways: local
// (the effect is written into the stored tile and nothing else runs), mqtt
// (one publish) or chain (a saved chain the owner listed); the last two
// are in list_actions_handlers.go. When a handler succeeds the effect is
// written into the tile as for local.

const (
	// itemUndoWindow is how long an action waits before it may run, so it
	// can be taken back. An action with `undo: false` does not wait.
	itemUndoWindow = 5 * time.Second
	// itemTombstoneTTL is how long a finished remove keeps hiding its row
	// (and a finished set keeps showing its flags) when the agent puts the
	// list again with the row as it was.
	itemTombstoneTTL = time.Hour
	// itemMaxAttempts is how often a failing handler is tried.
	itemMaxAttempts = 3

	// Each connection may send this many row actions at once, then this
	// many a second: far above triaging by hand, far below a loop.
	itemBurst = 30
	itemRate  = 10.0

	// itemActionClass is the policy record's class for a row action.
	itemActionClass = "surface.list.action"
	// itemActionTool is the policy record's tool.
	itemActionTool = "surface_item_action"
)

// itemActions is the queue and its worker. The zero value refuses every
// action as unavailable; initItemActions makes it work.
type itemActions struct {
	q    *itemQueue
	wake chan struct{}

	// undoWindow, tombstoneTTL and backoff are the constants above unless
	// a test set them.
	undoWindow   time.Duration
	tombstoneTTL time.Duration
	backoff      func(attempt int) time.Duration

	// stepTimeout and chainTimeout bound a chain run from a tap. chainsDir
	// and tools are the workspace's chains directory and the tool registry
	// unless a test set them.
	stepTimeout  time.Duration
	chainTimeout time.Duration
	chainsDir    func() string
	tools        itemTools

	// lastPass is when the worker last finished a pass over the queue
	// (unix nanoseconds), for the status check.
	lastPass atomic.Int64

	// runMu serializes passes over the queue (the worker's and a test's).
	runMu sync.Mutex

	// agent is the hand-over of `agent: true` actions (list_actions_agent.go).
	agent itemAgent

	// members are the members' entries running beside the worker.
	members sync.WaitGroup

	mu        sync.Mutex
	cancel    context.CancelFunc
	done      chan struct{}
	startedAt time.Time
}

func (g *Gateway) initItemActions(db func() *sql.DB) {
	ia := &g.itemActions
	ia.q = &itemQueue{db: db, now: time.Now}
	ia.wake = make(chan struct{}, 1)
	if ia.undoWindow == 0 {
		ia.undoWindow = itemUndoWindow
	}
	if ia.tombstoneTTL == 0 {
		ia.tombstoneTTL = itemTombstoneTTL
	}
	if ia.stepTimeout == 0 {
		ia.stepTimeout = itemChainStepTimeout
	}
	if ia.chainTimeout == 0 {
		ia.chainTimeout = itemChainTimeout
	}
	if ia.backoff == nil {
		ia.backoff = func(attempt int) time.Duration { return time.Duration(attempt) * 5 * time.Second }
	}
}

func (ia *itemActions) nudge() {
	if ia.wake == nil {
		return
	}
	select {
	case ia.wake <- struct{}{}:
	default:
	}
}

// ListCapable reports whether the client runs row actions: a connection
// that is shown a home screen, the owner's or a member's own, and declared
// surface.list.v1.
func (c *Client) ListCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return (c.home || c.memberHome) && c.list
}

func (c *Client) setListCapable(v bool) {
	c.mu.Lock()
	c.list = v
	c.mu.Unlock()
}

// JournalCapable reports whether the client knows the journal additions
// to lists (surface.list.v2). The others are sent lists they can draw and
// run (surface.LegacyListOp).
func (c *Client) JournalCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return (c.home || c.memberHome) && c.list && c.listV2
}

func (c *Client) setJournalCapable(v bool) {
	c.mu.Lock()
	c.listV2 = v
	c.mu.Unlock()
}

// HealthCapable reports whether the client draws the health scene
// additions (surface.health.v1). The others are sent a form made of
// nodes they know (surface.LegacyHealthOp).
func (c *Client) HealthCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.health
}

func (c *Client) setHealthCapable(v bool) {
	c.mu.Lock()
	c.health = v
	c.mu.Unlock()
}

func (c *Client) allowItemAction() bool {
	c.mu.Lock()
	if c.itemLimit == nil {
		c.itemLimit = ratelimit.NewTokenBuckets(itemBurst, itemRate, 1)
	}
	lim := c.itemLimit
	c.mu.Unlock()
	return lim.Allow("")
}

func (g *Gateway) sendItemResult(client *Client, res protocol.SurfaceItemResult) {
	now := time.Now()
	res.BaseMessage = protocol.BaseMessage{
		Type:      protocol.TypeSurfaceItemResult,
		ID:        fmt.Sprintf("si_%d", now.UnixNano()),
		Timestamp: now,
	}
	g.sendToClient(client, &res)
}

// itemAudit is one row action for the log and the policy decision record.
// It holds ids only: a row's title, preview and detail are text from
// outside (a mail subject) and never go near a log line.
type itemAudit struct {
	widget, node, item, action, op, tier string
}

// recordItem writes the log line and the policy decision record for one
// accepted or refused row action or undo.
func (g *Gateway) recordItem(client *Client, a itemAudit, result string) {
	attrs := []any{
		"component", "surface", "widget_id", a.widget, "node_id", a.node, "item_id", a.item,
		"action", a.action, "op_id", a.op, "tier", a.tier,
		"client", client.ClientName(), "client_id", client.ID, "result", result,
	}
	switch result {
	case "queued", "cancelled", "duplicate":
		g.logger.Info("list row action", attrs...)
	default:
		g.logger.Warn("list row action", attrs...)
	}
	eng := g.actionMQTT.audit
	if eng == nil {
		return
	}
	// The gateway's own fields come first and unquoted; the client's name,
	// which the client chose, last and quoted.
	purpose := fmt.Sprintf("result=%s action=%s op=%s tier=%s client=%q", result, a.action, a.op, a.tier, client.ClientName())
	target := a.widget
	if a.node != "" || a.item != "" {
		target = a.widget + "/" + a.node + "/" + a.item
	}
	eng.Observe(tapContext(client, ""), itemActionTool, purpose, []policy.Action{{Class: itemActionClass, Target: target}})
}

// handleSurfaceItemAction answers one surface_item_action. Every frame is
// answered; a refusal queues nothing.
func (g *Gateway) handleSurfaceItemAction(client *Client, msg *protocol.SurfaceItemAction) {
	opID := msg.OpID
	if !protocol.ValidOpID(opID) {
		opID = ""
	}
	audit := itemAudit{op: opID}
	refuse := func(code string) {
		g.recordItem(client, audit, "refused_"+code)
		g.sendItemResult(client, protocol.SurfaceItemResult{OpID: opID, Code: code})
	}
	// Only the owner's home screen has rows to act on; nothing else is
	// told more than that.
	ts := g.tilesOf(client)
	if ts == nil || !client.ListCapable() {
		refuse(protocol.ItemCodeForbidden)
		return
	}
	if opID == "" || (msg.Scope != "" && msg.Scope != surface.HomeScope) ||
		!surface.ValidID(msg.WidgetID) || !surface.ValidID(msg.NodeID) ||
		!surface.ValidID(msg.ItemID) || !surface.ValidID(msg.Action) {
		refuse(protocol.ItemCodeInvalid)
		return
	}
	audit = itemAudit{widget: msg.WidgetID, node: msg.NodeID, item: msg.ItemID, action: msg.Action, op: opID}
	ia := &g.itemActions
	if g.surface == nil || ia.q == nil {
		refuse(protocol.ItemCodeUnavailable)
		return
	}
	// A resend of an action already taken is answered whatever else is
	// going on: it asks for nothing new.
	if known, err := ia.q.get(opID); err != nil {
		refuse(protocol.ItemCodeUnavailable)
		return
	} else if known != nil {
		g.answerDuplicate(client, ts, audit, known)
		return
	}
	if g.draining() {
		refuse(protocol.ItemCodeDraining)
		return
	}
	if !client.allowItemAction() {
		refuse(protocol.ItemCodeRateLimited)
		return
	}
	if !ts.holds(client, msg.WidgetID) {
		refuse(surface.ItemCodeUnknownItem)
		return
	}
	key := itemKey{ts.key(msg.WidgetID), msg.NodeID, msg.ItemID}
	decl, code := g.listAction(ts.who, msg.WidgetID, msg.NodeID, msg.ItemID, msg.Action, ia.q.stateOf(key).Flags)
	if code != "" {
		refuse(code)
		return
	}
	if !decl.Choose(msg.Option) {
		refuse(surface.ItemCodeBadOption)
		return
	}
	// An action that asks for a line of text runs only with one.
	if decl.Input {
		text, ok := surface.CleanListInput(msg.Text)
		if !ok {
			refuse(surface.ItemCodeBadInput)
			return
		}
		decl.InputText = text
	} else if msg.Text != "" {
		refuse(surface.ItemCodeBadInput)
		return
	}
	// One that asks for a form runs only with every field filled in.
	if len(decl.Form) > 0 {
		values, ok := surface.CleanForm(decl.Form, msg.Form)
		if !ok {
			refuse(surface.ItemCodeBadInput)
			return
		}
		decl.FormValues = values
	} else if len(msg.Form) > 0 {
		refuse(surface.ItemCodeBadInput)
		return
	}
	tier, binding, code, why := g.planItemHandler(ts.who, decl, msg.WidgetID, msg.ItemID, opID)
	audit.tier = tier
	if code != "" {
		g.recordItem(client, audit, "refused_"+why)
		g.sendItemResult(client, protocol.SurfaceItemResult{OpID: opID, Code: code})
		return
	}
	now := ia.q.now()
	window := ia.undoWindow
	if !decl.Undo {
		window = 0
	}
	// An action for the agent waits past the undo window for as long as
	// its urgency allows: not_before is its deadline.
	due := now.Add(window)
	if tier == itemTierAgent {
		due = due.Add(g.itemAgentDelay(decl.Urgency))
	}
	known, code, err := ia.q.enqueue(itemEntry{
		OpID: opID, WidgetID: key.widget, NodeID: msg.NodeID, ItemID: msg.ItemID,
		Action: decl.ID, Ref: decl.Ref, Tier: tier, Binding: binding, Effect: decl.Effect, Flags: decl.Flags,
		EnqueuedAt: now, NotBefore: due, Client: client.ClientName(),
	})
	switch {
	case err != nil:
		g.logger.Error("list row action could not be queued", "component", "surface", "op_id", opID, "error", err)
		refuse(protocol.ItemCodeUnavailable)
		return
	case known != nil:
		g.answerDuplicate(client, ts, audit, known)
		return
	case code != "":
		refuse(code)
		return
	}
	g.recordItem(client, audit, "queued")
	g.sendItemResult(client, protocol.SurfaceItemResult{
		OpID: opID, OK: true, State: protocol.ItemResultQueued, UndoMS: window.Milliseconds(),
	})
	g.emitItemState(key, false)
	ia.nudge()
}

func (g *Gateway) answerDuplicate(client *Client, ts *pluginTileSet, audit itemAudit, known *itemEntry) {
	if who, _ := surface.SplitTileKey(known.WidgetID); who != ts.who {
		// Somebody else's action: nothing is said about it.
		g.recordItem(client, audit, "refused_foreign_op")
		g.sendItemResult(client, protocol.SurfaceItemResult{OpID: known.OpID, Code: protocol.ItemCodeInvalid})
		return
	}
	audit.tier = known.Tier
	g.recordItem(client, audit, "duplicate")
	g.sendItemResult(client, protocol.SurfaceItemResult{
		OpID: known.OpID, OK: true, State: protocol.ItemResultDuplicate, EntryState: known.State,
	})
}

// handleSurfaceItemUndo takes back an action that has not started. Unlike
// a new action it is taken while the gateway drains: it only stops work.
func (g *Gateway) handleSurfaceItemUndo(client *Client, msg *protocol.SurfaceItemUndo) {
	opID := msg.OpID
	if !protocol.ValidOpID(opID) {
		opID = ""
	}
	audit := itemAudit{op: opID, action: "undo"}
	refuse := func(code string) {
		g.recordItem(client, audit, "refused_"+code)
		g.sendItemResult(client, protocol.SurfaceItemResult{OpID: opID, Code: code})
	}
	ts := g.tilesOf(client)
	if ts == nil || !client.ListCapable() {
		refuse(protocol.ItemCodeForbidden)
		return
	}
	if opID == "" {
		refuse(protocol.ItemCodeInvalid)
		return
	}
	ia := &g.itemActions
	if g.surface == nil || ia.q == nil {
		refuse(protocol.ItemCodeUnavailable)
		return
	}
	if known, err := ia.q.get(opID); err != nil {
		refuse(protocol.ItemCodeUnavailable)
		return
	} else if known != nil {
		if who, _ := surface.SplitTileKey(known.WidgetID); who != ts.who {
			refuse(protocol.ItemCodeUnknownOp)
			return
		}
	}
	e, cancelled, err := ia.q.cancel(opID)
	switch {
	case err != nil:
		refuse(protocol.ItemCodeUnavailable)
		return
	case e == nil:
		refuse(protocol.ItemCodeUnknownOp)
		return
	}
	audit = itemAudit{widget: e.WidgetID, node: e.NodeID, item: e.ItemID, action: "undo:" + e.Action, op: opID, tier: e.Tier}
	if e.State != surface.ItemCancelled {
		refuse(protocol.ItemCodeTooLate)
		return
	}
	g.recordItem(client, audit, "cancelled")
	g.sendItemResult(client, protocol.SurfaceItemResult{OpID: opID, OK: true, State: protocol.ItemResultCancelled})
	if cancelled {
		g.emitItemState(e.key(), false)
		ia.nudge() // the tile's next entry may be due
	}
}

// emitItemState tells list clients how a row stands now. commit marks a
// state the gateway also wrote into the stored tile.
func (g *Gateway) emitItemState(k itemKey, commit bool) {
	if g.surface == nil || g.itemActions.q == nil {
		return
	}
	if who, _ := surface.SplitTileKey(k.widget); who != "" {
		// A member's home is always sent whole, its rows' states with it.
		g.deliverMemberHome(who)
		return
	}
	g.surface.EmitHomeItemState(k.widget, k.node, k.item, func() surface.ItemState {
		st := g.itemActions.q.stateOf(k)
		st.Commit = commit
		return st
	})
}

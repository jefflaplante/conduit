package gateway

import (
	"context"
	"errors"
	"time"

	"conduit/internal/surface"
)

// The worker of the row action queue (list_actions.go), and the overlay
// it and the queue give every home tile that is sent.

// startItemActions starts the worker. Entries a previous run had claimed
// go back in the queue first: that run is gone, and a handler is run at
// least once, never assumed to have finished.
func (g *Gateway) startItemActions(ctx context.Context) {
	ia := &g.itemActions
	if ia.q == nil {
		return
	}
	ia.mu.Lock()
	defer ia.mu.Unlock()
	if ia.cancel != nil {
		return
	}
	if n, err := ia.q.requeueClaimed(true); err != nil {
		g.logger.Warn("list row actions: the queue could not be read at startup", "component", "surface", "error", err)
	} else if n > 0 {
		g.logger.Info("list row actions: entries in flight at the last stop are queued again", "component", "surface", "entries", n)
	}
	wctx, cancel := context.WithCancel(ctx)
	ia.cancel, ia.done, ia.startedAt = cancel, make(chan struct{}), time.Now()
	done := ia.done
	go func() {
		defer close(done)
		g.runSafe("list_actions", nil, func() { g.itemWorker(wctx) })
	}()
}

// stopItemActions stops the worker and waits for the entry in flight.
// What is still queued stays in the table for the next start.
func (g *Gateway) stopItemActions(ctx context.Context) {
	ia := &g.itemActions
	ia.mu.Lock()
	cancel, done := ia.cancel, ia.done
	ia.cancel, ia.done = nil, nil
	ia.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	select {
	case <-done:
	case <-ctx.Done():
		g.logger.Warn("list row actions: the worker did not stop in time", "component", "surface")
		return
	}
	// The agent's turns were cancelled with the worker; wait for them to
	// put their batches down.
	turns := make(chan struct{})
	go func() { ia.agent.wg.Wait(); ia.members.Wait(); close(turns) }()
	select {
	case <-turns:
	case <-ctx.Done():
		g.logger.Warn("list row actions: an agent turn did not stop in time", "component", "surface")
	}
}

// itemIdleWait is the longest the worker sleeps with nothing due: leases
// and finished entries are looked at again at least this often.
const itemIdleWait = time.Minute

func (g *Gateway) itemWorker(ctx context.Context) {
	ia := &g.itemActions
	for ctx.Err() == nil {
		if g.runItemActionsOnce(ctx) > 0 {
			continue // more may have come due behind what just ran
		}
		wait := itemIdleWait
		if _, next := g.startItemAgentTurns(ctx); !next.IsZero() {
			if d := next.Sub(ia.q.now()); d < wait {
				wait = d
			}
		}
		if next := ia.q.nextWake(ia.tombstoneTTL); !next.IsZero() {
			if d := next.Sub(ia.q.now()); d < wait {
				wait = d
			}
		}
		if wait < 10*time.Millisecond {
			wait = 10 * time.Millisecond
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-ia.wake:
		case <-t.C:
		}
		t.Stop()
	}
}

// runItemActionsOnce makes one pass: expired leases go back in the queue,
// every tile's due entry is run, and finished entries past their time stop
// changing their rows. It returns how many entries it ran.
func (g *Gateway) runItemActionsOnce(ctx context.Context) int {
	ia := &g.itemActions
	if ia.q == nil {
		return 0
	}
	ia.runMu.Lock()
	defer ia.runMu.Unlock()
	if _, err := ia.q.requeueClaimed(false); err != nil {
		if !errors.Is(err, errNoItemDB) {
			g.logger.Warn("list row actions: the queue could not be read", "component", "surface", "error", err)
		}
		return 0
	}
	claimed, err := ia.q.claimDue()
	if err != nil {
		g.logger.Warn("list row actions: entries could not be claimed", "component", "surface", "error", err)
	}
	ran := 0
	for _, e := range claimed {
		if ctx.Err() != nil {
			break // still claimed: queued again at the next start
		}
		if who, _ := surface.SplitTileKey(e.WidgetID); who != "" {
			// A member's call waits for a process slot of theirs: nobody
			// else's row waits with it. One per tile, as everywhere.
			ia.members.Add(1)
			g.goSafe("list_actions_member", nil, func() {
				defer ia.members.Done()
				g.runItemEntry(ctx, e)
				ia.nudge()
			})
			continue
		}
		g.runItemEntry(ctx, e)
		ran++
	}
	g.expireItemTombstones()
	ia.lastPass.Store(time.Now().UnixNano())
	return ran
}

// runItemEntry runs one claimed entry and records how it ended.
func (g *Gateway) runItemEntry(ctx context.Context, e itemEntry) {
	ia := &g.itemActions
	// The handler finishes even if the gateway begins to stop: it is
	// bounded by its own time limits, and stopItemActions waits for it.
	hctx := context.WithoutCancel(ctx)
	var err error
	switch e.Tier {
	case itemTierLocal:
	case itemTierMQTT:
		err = g.runItemMQTT(hctx, e)
	case itemTierChain:
		err = g.runItemChain(hctx, e)
	case itemTierPlugin, itemTierMemberPlugin:
		err = g.runItemPlugin(hctx, e)
	default:
		err = finalf("no handler for tier %s", e.Tier)
	}
	if err == nil {
		// Write the effect into the stored tile, so it is there at the
		// agent's next read. For local this is all the handler does. Done
		// before the entry is marked: a crash in between runs a local
		// entry again, which changes nothing the second time.
		if who, id := surface.SplitTileKey(e.WidgetID); who != "" {
			err = g.surface.CommitMemberListItem(who, id, e.NodeID, e.ItemID, e.Effect, e.Flags)
		} else {
			err = g.surface.CommitHomeListItem(e.WidgetID, e.NodeID, e.ItemID, e.Effect, e.Flags)
		}
	}
	if err != nil {
		var final errItemFinal
		if !errors.As(err, &final) && e.Attempts < itemMaxAttempts {
			g.logger.Warn("list row action failed; it will be tried again", "component", "surface",
				"op_id", e.OpID, "action", e.Action, "attempt", e.Attempts, "error", err)
			if rerr := ia.q.retryLater(e.OpID, ia.q.now().Add(ia.backoff(e.Attempts)), err.Error()); rerr != nil {
				g.logger.Error("list row action could not be queued again", "component", "surface", "op_id", e.OpID, "error", rerr)
			}
			return // the row keeps its waiting look
		}
		g.logger.Error("list row action failed", "component", "surface",
			"op_id", e.OpID, "widget_id", e.WidgetID, "item_id", e.ItemID, "action", e.Action, "attempts", e.Attempts, "error", itemLogError(e, err))
		if ferr := ia.q.finish(e, surface.ItemFailed, err.Error()); ferr != nil {
			g.logger.Error("list row action could not be marked failed", "component", "surface", "op_id", e.OpID, "error", ferr)
		}
		g.emitItemState(e.key(), false)
		return
	}
	if ferr := ia.q.finish(e, surface.ItemDone, ""); ferr != nil {
		g.logger.Error("list row action could not be marked done", "component", "surface", "op_id", e.OpID, "error", ferr)
		return
	}
	g.logger.Info("list row action done", "component", "surface",
		"op_id", e.OpID, "widget_id", e.WidgetID, "item_id", e.ItemID, "action", e.Action, "tier", e.Tier)
	g.emitItemState(e.key(), e.Effect == "remove" || e.Effect == "set")
}

// expireItemTombstones settles finished entries that have changed their
// row for long enough, and tells clients how those rows stand now.
func (g *Gateway) expireItemTombstones() {
	ia := &g.itemActions
	done, err := ia.q.query(`WHERE settled = 0 AND state = 'done'`)
	if err != nil || len(done) == 0 {
		return
	}
	now := ia.q.now()
	var ids []string
	var keys []itemKey
	seen := map[itemKey]bool{}
	for _, e := range done {
		if e.FinishedAt.IsZero() || e.FinishedAt.Add(ia.tombstoneTTL).After(now) {
			continue
		}
		ids = append(ids, e.OpID)
		if !seen[e.key()] {
			seen[e.key()] = true
			keys = append(keys, e.key())
		}
	}
	if err := ia.q.settle(ids); err != nil {
		return
	}
	for _, k := range keys {
		g.emitItemState(k, false)
	}
}

// noteHomeOpForItems brings the queue in line with a home op that is
// about to go out. A tile that is removed takes its entries with it. A
// put with the agent's new version of a list settles what that version
// agrees with: a finished remove whose row it leaves out, finished sets
// whose flags it has, and anything finished on a row it no longer has.
// What is still waiting stays, and so does a finished remove whose row the
// put still has: that row stays hidden until the entry's time is up.
// Called under the hub's home lock.
func (g *Gateway) noteHomeOpForItems(op *surface.Op) { g.noteTileOpForItems("", op) }

// noteTileOpForItems is noteHomeOpForItems for a tile of person who ("" for
// the owner).
func (g *Gateway) noteTileOpForItems(who string, op *surface.Op) {
	q := g.itemActions.q
	if q == nil || op == nil {
		return
	}
	switch op.Op {
	case surface.OpWidgetRemove:
		_ = q.dropWidget(tileKey(who, op.WidgetID))
	case surface.OpWidgetClear:
		_ = q.dropWidget("") // the owner's
	case surface.OpWidgetPut:
		if op.Widget == nil || op.Restated {
			return
		}
		entries, err := q.unsettled(tileKey(who, op.Widget.ID))
		if err != nil || len(entries) == 0 {
			return
		}
		byRow := map[itemKey][]itemEntry{}
		for _, e := range entries {
			byRow[e.key()] = append(byRow[e.key()], e)
		}
		var settle []string
		for k, list := range byRow {
			row := surface.ListRowOf(op.Widget.Root, k.node, k.item)
			var sets []itemEntry
			for _, e := range list {
				finished := e.State == surface.ItemDone || e.State == surface.ItemFailed
				switch {
				case !finished:
				case !row.Present:
					settle = append(settle, e.OpID)
				case e.State == surface.ItemDone && e.Effect == "set":
					sets = append(sets, e)
				}
			}
			if !row.Present || len(sets) == 0 {
				continue
			}
			// The flags the finished sets leave the row with, in order.
			want := map[string]bool{}
			for _, e := range sets {
				for f, v := range e.Flags {
					want[f] = v
				}
			}
			agrees := true
			for f, v := range want {
				if row.Flags[f] != v {
					agrees = false
				}
			}
			if agrees {
				for _, e := range sets {
					settle = append(settle, e.OpID)
				}
			}
		}
		_ = q.settle(settle)
	}
}

// withItemStates is op as a list client takes it: a snapshot carries the
// overlay of every row that has one, a widget.put that tile's. Other ops
// are returned as they are.
func (g *Gateway) withItemStates(op *surface.Op) *surface.Op { return g.withItemStatesOf("", op) }

// withItemStatesOf is withItemStates for person who's home ("" for the
// owner's): nobody is sent the state of another's rows.
func (g *Gateway) withItemStatesOf(who string, op *surface.Op) *surface.Op {
	q := g.itemActions.q
	if q == nil || op == nil {
		return op
	}
	switch op.Op {
	case surface.OpSnapshot:
		out := *op
		out.ItemStates = q.statesOf(who, "")
		return &out
	case surface.OpWidgetPut:
		if op.Widget == nil {
			return op
		}
		out := *op
		out.ItemStates = q.statesOf(who, op.Widget.ID)
		return &out
	}
	return op
}

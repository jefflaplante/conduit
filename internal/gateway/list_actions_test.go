package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/policy"
	"conduit/internal/protocol"
	"conduit/internal/surface"
)

const listTile = `{"type":"stack","children":[{"type":"list","id":"rows",
 "actions":[
  {"id":"read","label":"Read","local":true,"effect":"set","set":{"unread":false},"alt_label":"Unread"},
  {"id":"archive","label":"Archive","local":true,"effect":"remove"},
  {"id":"trash","label":"Trash","local":true,"effect":"remove","undo":false},
  {"id":"remind","label":"Remind","local":true},
  {"id":"hidden","label":"Hidden","local":true}],
 "leading":["read","remind"],"trailing":["archive","trash"],
 "items":[
  {"id":"m1","title":"Acme Billing","preview":"SECRET-PREVIEW","unread":true,"ref":"msg-0001"},
  {"id":"m2","title":"Rex","detail":"SECRET-DETAIL"},
  {"id":"m3","title":"projects.alpha","unread":true}]}]}`

// listHarness is a gateway with a list tile on the home screen, the row
// action queue over a real gateway DB, and a clock the test moves.
type listHarness struct {
	*pagesHarness
	t     *testing.T
	now   time.Time
	audit *memPolicyRecorder
	ops   int
}

func newListHarness(t *testing.T) *listHarness {
	t.Helper()
	h := &listHarness{pagesHarness: newPagesHarness(t), t: t, now: time.Date(2026, 1, 1, 9, 41, 0, 0, time.UTC), audit: &memPolicyRecorder{}}
	h.wire(h.gw)
	h.putTile(listTile)
	return h
}

// wire gives gw the queue over the harness's database and clock.
func (h *listHarness) wire(gw *Gateway) {
	gw.initItemActions(func() *sql.DB { return h.db })
	if gw.surface != nil {
		gw.surface.SetTapChains(tapChainGate{gw})
		gw.surface.SetItemActionResolver(itemResolver{gw})
	}
	gw.itemActions.q.now = func() time.Time { return h.now }
	gw.actionMQTT.audit = policy.New(config.ToolPolicyConfig{}.Resolve(nil), h.audit)
}

func (h *listHarness) putTile(root string) {
	h.t.Helper()
	var node surface.Node
	if err := json.Unmarshal([]byte(root), &node); err != nil {
		h.t.Fatal(err)
	}
	if _, err := h.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "inbox", Title: "Inbox", Root: node}}); err != nil {
		h.t.Fatal(err)
	}
}

// listClient registers an owner home client that declared surface.list.v1.
func (h *listHarness) listClient(id string) *Client {
	c := h.connect(id, true)
	c.setListCapable(true)
	return c
}

func (h *listHarness) opID() string {
	h.ops++
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", h.ops)
}

func (h *listHarness) act(c *Client, item, action, op string) map[string]interface{} {
	h.t.Helper()
	h.gw.handleSurfaceItemAction(c, &protocol.SurfaceItemAction{
		Scope: "home", WidgetID: "inbox", NodeID: "rows", ItemID: item, Action: action, OpID: op,
	})
	return nextOfType(h.t, c, string(protocol.TypeSurfaceItemResult))
}

func (h *listHarness) undo(c *Client, op string) map[string]interface{} {
	h.t.Helper()
	h.gw.handleSurfaceItemUndo(c, &protocol.SurfaceItemUndo{OpID: op})
	return nextOfType(h.t, c, string(protocol.TypeSurfaceItemResult))
}

func (h *listHarness) run() int { return h.gw.runItemActionsOnce(context.Background()) }

// rows is the stored tile's rows, as "id" or "id*" when unread.
func (h *listHarness) rows() string {
	w, _ := h.hub.HomeWidget("inbox")
	var out []string
	for _, id := range []string{"m1", "m2", "m3"} {
		if row := surface.ListRowOf(w.Root, "rows", id); row.Present {
			if row.Flags["unread"] {
				id += "*"
			}
			out = append(out, id)
		}
	}
	return strings.Join(out, ",")
}

func drain(c *Client) {
	for {
		select {
		case <-c.Send:
		default:
			return
		}
	}
}

// itemFrames returns everything sent to c since the last drain.
func itemFrames(t *testing.T, c *Client) []map[string]interface{} {
	t.Helper()
	var out []map[string]interface{}
	for {
		select {
		case data := <-c.Send:
			var m map[string]interface{}
			if err := json.Unmarshal(data, &m); err != nil {
				t.Fatal(err)
			}
			out = append(out, m)
		default:
			return out
		}
	}
}

// itemStateOp is the one item.state op among fs, or nil.
func itemStateOp(fs []map[string]interface{}) map[string]interface{} {
	for _, f := range fs {
		if f["type"] == "surface_op" && f["op"] == surface.OpItemState {
			return f
		}
	}
	return nil
}

func wantResult(t *testing.T, res map[string]interface{}, ok bool, state, code string) {
	t.Helper()
	gotOK, _ := res["ok"].(bool)
	gotState, _ := res["state"].(string)
	gotCode, _ := res["code"].(string)
	if gotOK != ok || gotState != state || gotCode != code {
		t.Fatalf("result = %v, want ok=%v state=%q code=%q", res, ok, state, code)
	}
}

// Who may act on a row, and on what: every refusal has its code, queues
// nothing and leaves the tile alone.
func TestListActionRefusals(t *testing.T) {
	h := newListHarness(t)
	count := func() (n int) {
		_ = h.db.QueryRow(`SELECT COUNT(*) FROM surface_item_actions`).Scan(&n)
		return n
	}

	// Not shown the home screen; shown it without surface.list.v1; a
	// household member, whose connection is never shown the owner's.
	stranger := newTestWSClient("stranger")
	stranger.setListCapable(true)
	plain := h.connect("plain", true)
	member := newTestWSClient("member")
	member.Owner = false
	member.setMemberHomeCapable(true)
	member.setListCapable(true)
	for _, c := range []*Client{stranger, plain, member} {
		wantResult(t, h.act(c, "m1", "archive", h.opID()), false, "", protocol.ItemCodeForbidden)
		wantResult(t, h.undo(c, h.opID()), false, "", protocol.ItemCodeForbidden)
	}

	owner := h.listClient("owner")
	send := func(msg protocol.SurfaceItemAction) map[string]interface{} {
		t.Helper()
		h.gw.handleSurfaceItemAction(owner, &msg)
		return nextOfType(t, owner, string(protocol.TypeSurfaceItemResult))
	}
	ok := protocol.SurfaceItemAction{Scope: "home", WidgetID: "inbox", NodeID: "rows", ItemID: "m1", Action: "archive"}
	for name, edit := range map[string]func(*protocol.SurfaceItemAction){
		"no op id":         func(m *protocol.SurfaceItemAction) { m.OpID = "" },
		"op id not a uuid": func(m *protocol.SurfaceItemAction) { m.OpID = "op-1" },
		"op id too long":   func(m *protocol.SurfaceItemAction) { m.OpID = strings.Repeat("a", 200) },
		"another scope":    func(m *protocol.SurfaceItemAction) { m.Scope = "session" },
		"widget id":        func(m *protocol.SurfaceItemAction) { m.WidgetID = "not an id!" },
		"node id":          func(m *protocol.SurfaceItemAction) { m.NodeID = "" },
		"item id":          func(m *protocol.SurfaceItemAction) { m.ItemID = strings.Repeat("x", 500) },
		"action id":        func(m *protocol.SurfaceItemAction) { m.Action = "{{item.id}}" },
	} {
		msg := ok
		msg.OpID = h.opID()
		edit(&msg)
		res := send(msg)
		if res["code"] != protocol.ItemCodeInvalid {
			t.Errorf("%s: %v", name, res)
		}
	}
	for name, tc := range map[string]struct{ widget, node, item, action, code string }{
		"no such tile":   {"outbox", "rows", "m1", "archive", surface.ItemCodeUnknownItem},
		"no such list":   {"inbox", "other", "m1", "archive", surface.ItemCodeUnknownItem},
		"no such row":    {"inbox", "rows", "m9", "archive", surface.ItemCodeUnknownItem},
		"no such action": {"inbox", "rows", "m1", "delete", surface.ItemCodeUnknownAction},
		"not on a side":  {"inbox", "rows", "m1", "hidden", surface.ItemCodeNotOffered},
	} {
		res := send(protocol.SurfaceItemAction{Scope: "home", WidgetID: tc.widget, NodeID: tc.node, ItemID: tc.item, Action: tc.action, OpID: h.opID()})
		if res["code"] != tc.code || res["ok"] == true {
			t.Errorf("%s: %v, want %s", name, res, tc.code)
		}
	}
	// An undo for an op nobody queued.
	wantResult(t, h.undo(owner, h.opID()), false, "", protocol.ItemCodeUnknownOp)
	wantResult(t, h.undo(owner, "nope"), false, "", protocol.ItemCodeInvalid)

	if count() != 0 || h.rows() != "m1*,m2,m3*" {
		t.Fatalf("refusals left %d entries, rows %s", count(), h.rows())
	}
	if fs := itemFrames(t, plain); itemStateOp(fs) != nil {
		t.Fatalf("a refusal sent a row state: %v", fs)
	}

	// Draining: nothing new is taken, a known op is still answered.
	first := h.opID()
	wantResult(t, h.act(owner, "m2", "archive", first), true, protocol.ItemResultQueued, "")
	h.gw.shutdownMgr = NewShutdownManager(h.gw.logger, h.gw)
	h.gw.shutdownMgr.state.Store(int32(StateDraining))
	wantResult(t, h.act(owner, "m1", "archive", h.opID()), false, "", protocol.ItemCodeDraining)
	wantResult(t, h.act(owner, "m2", "archive", first), true, protocol.ItemResultDuplicate, "")
	wantResult(t, h.undo(owner, first), true, protocol.ItemResultCancelled, "")
	h.gw.shutdownMgr = nil

	// The rate limit is the connection's own.
	limited := 0
	for i := 0; i < itemBurst+5; i++ {
		if res := h.act(owner, "m3", "hidden", h.opID()); res["code"] == protocol.ItemCodeRateLimited {
			limited++
		}
	}
	if limited < 4 {
		t.Fatalf("%d of %d frames were rate limited", limited, itemBurst+5)
	}
	other := h.listClient("other")
	wantResult(t, h.act(other, "m3", "hidden", h.opID()), false, "", surface.ItemCodeNotOffered)
}

// A swipe to archive: queued with its undo window, hidden at once on every
// list client, taken back by undo, and after the window written into the
// tile, when undo is too late.
func TestListActionQueueUndoAndCommit(t *testing.T) {
	h := newListHarness(t)
	owner, second, plain := h.listClient("owner"), h.listClient("second"), h.connect("plain", true)
	drain(plain)

	op1 := h.opID()
	res := h.act(owner, "m1", "archive", op1)
	wantResult(t, res, true, protocol.ItemResultQueued, "")
	if res["undo_ms"] != float64(5000) || res["op_id"] != op1 {
		t.Fatalf("result = %v", res)
	}
	for _, c := range []*Client{owner, second} {
		op := itemStateOp(itemFrames(t, c))
		if op == nil || op["widget_id"] != "inbox" || op["node_id"] != "rows" || op["item_id"] != "m1" {
			t.Fatalf("%s: item.state = %v", c.ID, op)
		}
		st, _ := op["state"].(map[string]interface{})
		if st["hidden"] != true || st["commit"] != nil {
			t.Fatalf("%s: state = %v", c.ID, st)
		}
	}
	if fs := itemFrames(t, plain); len(fs) != 0 {
		t.Fatalf("a client without surface.list.v1 was sent %v", fs)
	}
	if h.rows() != "m1*,m2,m3*" {
		t.Fatalf("the tile changed before the action ran: %s", h.rows())
	}

	// The same op again changes nothing and says where the entry stands.
	dup := h.act(second, "m1", "archive", op1)
	wantResult(t, dup, true, protocol.ItemResultDuplicate, "")
	if dup["entry_state"] != surface.ItemQueued || itemStateOp(itemFrames(t, owner)) != nil {
		t.Fatalf("duplicate = %v", dup)
	}
	// Another action on a row that is on its way out.
	wantResult(t, h.act(owner, "m1", "read", h.opID()), false, "", protocol.ItemCodeBusy)

	// Within the window nothing runs.
	h.now = h.now.Add(4 * time.Second)
	if n := h.run(); n != 0 {
		t.Fatalf("ran %d entries inside the undo window", n)
	}
	// Undo, from the other device.
	wantResult(t, h.undo(second, op1), true, protocol.ItemResultCancelled, "")
	op := itemStateOp(itemFrames(t, owner))
	if st, _ := op["state"].(map[string]interface{}); op == nil || len(st) != 0 {
		t.Fatalf("after undo: %v", op)
	}
	wantResult(t, h.undo(second, op1), true, protocol.ItemResultCancelled, "") // again: still cancelled
	h.now = h.now.Add(time.Minute)
	if n := h.run(); n != 0 || h.rows() != "m1*,m2,m3*" {
		t.Fatalf("a cancelled entry ran: %d %s", n, h.rows())
	}

	// Again, and this time it runs.
	drain(owner)
	drain(second)
	op2 := h.opID()
	wantResult(t, h.act(owner, "m1", "archive", op2), true, protocol.ItemResultQueued, "")
	drain(owner)
	h.now = h.now.Add(5 * time.Second)
	if n := h.run(); n != 1 || h.rows() != "m2,m3*" {
		t.Fatalf("ran %d, rows %s", n, h.rows())
	}
	done := itemStateOp(itemFrames(t, owner))
	if st, _ := done["state"].(map[string]interface{}); done == nil || st["hidden"] != true || st["commit"] != true {
		t.Fatalf("after the action ran: %v", done)
	}
	wantResult(t, h.undo(owner, op2), false, "", protocol.ItemCodeTooLate)
	dup = h.act(owner, "m1", "archive", op2)
	if dup["entry_state"] != surface.ItemDone {
		t.Fatalf("duplicate of a done op = %v", dup)
	}
	// The row is gone for a new action too.
	wantResult(t, h.act(owner, "m1", "archive", h.opID()), false, "", surface.ItemCodeUnknownItem)

	// undo: false does not wait, and says so.
	res = h.act(owner, "m2", "trash", h.opID())
	if res["undo_ms"] != nil && res["undo_ms"] != float64(0) {
		t.Fatalf("undo_ms = %v", res["undo_ms"])
	}
	if n := h.run(); n != 1 || h.rows() != "m3*" {
		t.Fatalf("ran %d, rows %s", n, h.rows())
	}
}

// Mark read: the flags show at once, are written when it runs, and the
// same action on the row is then its opposite.
func TestListActionSetTogglesFlags(t *testing.T) {
	h := newListHarness(t)
	owner := h.listClient("owner")
	wantResult(t, h.act(owner, "m1", "read", h.opID()), true, protocol.ItemResultQueued, "")
	st, _ := itemStateOp(itemFrames(t, owner))["state"].(map[string]interface{})
	if flags, _ := st["flags"].(map[string]interface{}); flags["unread"] != false || len(flags) != 1 {
		t.Fatalf("state = %v", st)
	}
	// Before it runs, the action is already the opposite: the row shows read.
	wantResult(t, h.act(owner, "m1", "read", h.opID()), true, protocol.ItemResultQueued, "")
	st, _ = itemStateOp(itemFrames(t, owner))["state"].(map[string]interface{})
	if flags, _ := st["flags"].(map[string]interface{}); flags["unread"] != true {
		t.Fatalf("second state = %v", st)
	}
	// One entry of a tile at a time, oldest first.
	h.now = h.now.Add(6 * time.Second)
	if n := h.run(); n != 1 || h.rows() != "m1,m2,m3*" {
		t.Fatalf("first pass ran %d, rows %s", n, h.rows())
	}
	if n := h.run(); n != 1 || h.rows() != "m1*,m2,m3*" {
		t.Fatalf("second pass ran %d, rows %s", n, h.rows())
	}
	// A keep marks the row while it waits and leaves nothing behind.
	drain(owner)
	wantResult(t, h.act(owner, "m2", "remind", h.opID()), true, protocol.ItemResultQueued, "")
	st, _ = itemStateOp(itemFrames(t, owner))["state"].(map[string]interface{})
	if st["pending"] != "remind" {
		t.Fatalf("keep state = %v", st)
	}
	h.now = h.now.Add(6 * time.Second)
	h.run()
	st, _ = itemStateOp(itemFrames(t, owner))["state"].(map[string]interface{})
	if len(st) != 0 {
		t.Fatalf("after a keep ran: %v", st)
	}
}

// Entries of one tile run in the order they were queued: a later one never
// passes an earlier one that still waits out its undo window.
func TestListActionOrder(t *testing.T) {
	h := newListHarness(t)
	owner := h.listClient("owner")
	h.act(owner, "m1", "archive", h.opID()) // waits 5 s
	h.now = h.now.Add(time.Second)
	h.act(owner, "m2", "trash", h.opID()) // no undo window, but behind m1
	if n := h.run(); n != 0 || h.rows() != "m1*,m2,m3*" {
		t.Fatalf("the later entry ran first: %d %s", n, h.rows())
	}
	h.now = h.now.Add(4 * time.Second)
	if n := h.run(); n != 1 || h.rows() != "m2,m3*" {
		t.Fatalf("first pass: %d %s", n, h.rows())
	}
	if n := h.run(); n != 1 || h.rows() != "m3*" {
		t.Fatalf("second pass: %d %s", n, h.rows())
	}
}

// The agent puts the list again from its source, which still has the row
// the user archived: the row stays hidden, on the wire and at a later
// snapshot, until the source catches up or an hour passes.
func TestListActionOverlayOutlivesAnAgentPut(t *testing.T) {
	h := newListHarness(t)
	owner, plain := h.listClient("owner"), h.connect("plain", true)
	h.act(owner, "m1", "archive", h.opID())
	h.act(owner, "m3", "read", h.opID())

	states := func(f map[string]interface{}) string {
		raw, _ := f["item_states"].([]interface{})
		var out []string
		for _, r := range raw {
			s := r.(map[string]interface{})
			desc := fmt.Sprint(s["widget_id"], "/", s["node_id"], "/", s["item_id"])
			if s["hidden"] == true {
				desc += " hidden"
			}
			if fl, ok := s["flags"].(map[string]interface{}); ok {
				desc += fmt.Sprint(" unread=", fl["unread"])
			}
			out = append(out, desc)
		}
		return strings.Join(out, "; ")
	}
	lastPut := func(c *Client) map[string]interface{} {
		t.Helper()
		var put map[string]interface{}
		for _, f := range itemFrames(t, c) {
			if f["op"] == surface.OpWidgetPut {
				put = f
			}
		}
		if put == nil {
			t.Fatalf("%s was sent no widget.put", c.ID)
		}
		return put
	}

	// While the entries still wait: a put carries the overlay, to list
	// clients only, and the entries are untouched.
	drain(owner)
	drain(plain)
	h.putTile(listTile)
	if got := states(lastPut(owner)); got != "inbox/rows/m1 hidden; inbox/rows/m3 unread=false" {
		t.Fatalf("put while waiting: %q", got)
	}
	if put := lastPut(plain); put["item_states"] != nil {
		t.Fatalf("a client without surface.list.v1 got states: %v", put["item_states"])
	}

	h.now = h.now.Add(6 * time.Second)
	h.run()
	h.run()
	if h.rows() != "m2,m3" {
		t.Fatalf("rows after both ran: %s", h.rows())
	}

	// The source has not caught up: the same rows again.
	drain(owner)
	h.putTile(listTile)
	if h.rows() != "m1*,m2,m3*" {
		t.Fatalf("the stored tile is the agent's: %s", h.rows())
	}
	if got := states(lastPut(owner)); got != "inbox/rows/m1 hidden; inbox/rows/m3 unread=false" {
		t.Fatalf("put after the actions ran: %q", got)
	}
	// A client that connects now is told the same.
	late := h.listClient("late")
	h.gw.sendHomeSnapshot(late)
	if got := states(nextOfType(t, late, "surface_op")); got != "inbox/rows/m1 hidden; inbox/rows/m3 unread=false" {
		t.Fatalf("snapshot: %q", got)
	}
	h.gw.sendHomeSnapshot(plain)
	if snap := nextOfType(t, plain, "surface_op"); snap["item_states"] != nil {
		t.Fatalf("snapshot without surface.list.v1: %v", snap["item_states"])
	}

	// The gateway's own restatement of the tile (the user closes it) says
	// nothing about the rows.
	var node surface.Node
	_ = json.Unmarshal([]byte(listTile), &node)
	if _, err := h.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{
		ID: "inbox", Title: "Inbox", Root: node, Refresh: &surface.Refresh{Every: "1d", Instructions: "Read the inbox"},
	}}); err != nil {
		t.Fatal(err)
	}
	drain(owner)
	h.gw.handleSurfaceDismiss(owner, &protocol.SurfaceDismiss{Scope: "home", WidgetID: "inbox"})
	if got := states(lastPut(owner)); got != "inbox/rows/m1 hidden; inbox/rows/m3 unread=false" {
		t.Fatalf("after a dismiss: %q", got)
	}

	// The source catches up on m3 (now read) but not on m1.
	h.putTile(strings.Replace(listTile, `{"id":"m3","title":"projects.alpha","unread":true}`, `{"id":"m3","title":"projects.alpha"}`, 1))
	if got := states(lastPut(owner)); got != "inbox/rows/m1 hidden" {
		t.Fatalf("after the source agreed on m3: %q", got)
	}
	// An hour on, the gateway stops hiding m1 and says so.
	h.now = h.now.Add(59 * time.Minute)
	h.run()
	if op := itemStateOp(itemFrames(t, owner)); op != nil {
		t.Fatalf("the row came back early: %v", op)
	}
	h.now = h.now.Add(2 * time.Minute)
	h.run()
	op := itemStateOp(itemFrames(t, owner))
	if st, _ := op["state"].(map[string]interface{}); op == nil || op["item_id"] != "m1" || len(st) != 0 {
		t.Fatalf("at expiry: %v", op)
	}
	h.putTile(listTile)
	if got := states(lastPut(owner)); got != "" {
		t.Fatalf("after expiry: %q", got)
	}
}

// A put that leaves the archived row out settles it at once: the same id
// arriving later is a new row.
func TestListActionSettlesWhenTheSourceDropsTheRow(t *testing.T) {
	h := newListHarness(t)
	owner := h.listClient("owner")
	h.act(owner, "m1", "archive", h.opID())
	h.now = h.now.Add(6 * time.Second)
	h.run()
	without := strings.Replace(listTile, `{"id":"m1","title":"Acme Billing","preview":"SECRET-PREVIEW","unread":true,"ref":"msg-0001"},`, "", 1)
	h.putTile(without)
	h.putTile(listTile)
	if h.gw.itemActions.q.statesOf("", "inbox") != nil {
		t.Fatalf("states = %+v", h.gw.itemActions.q.statesOf("", "inbox"))
	}
	wantResult(t, h.act(owner, "m1", "archive", h.opID()), true, protocol.ItemResultQueued, "")

	// Removing the tile ends what waited on it.
	if _, err := h.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetRemove, WidgetID: "inbox"}); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(time.Minute)
	if n := h.run(); n != 0 || h.gw.itemActions.q.statesOf("", "") != nil {
		t.Fatalf("after the tile was removed: ran %d, states %+v", n, h.gw.itemActions.q.statesOf("", ""))
	}
}

// A restart in the middle: what was queued or in flight is still there,
// shown to a client that reconnects, and runs.
func TestListActionSurvivesRestart(t *testing.T) {
	h := newListHarness(t)
	owner := h.listClient("owner")
	op1, op2 := h.opID(), h.opID()
	h.act(owner, "m1", "archive", op1)
	h.act(owner, "m3", "read", op2)
	h.now = h.now.Add(6 * time.Second)
	// The first is claimed and the gateway stops before it ran.
	if claimed, err := h.gw.itemActions.q.claimDue(); err != nil || len(claimed) != 1 || claimed[0].OpID != op1 {
		t.Fatalf("claimDue = %+v %v", claimed, err)
	}

	// A second gateway over the same database and saved home screen.
	gw2, _, _ := newTestGatewayWithRouter(t)
	hub2 := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	hub2.SetHomePersister(h.store)
	hub2.SetRefreshScheduler(nopRefresher{})
	hub2.SetHomeDeliverer(gw2.deliverHomeOp)
	gw2.surface = hub2
	h.wire(gw2)
	h.gw, h.hub = gw2, hub2

	back := h.listClient("back")
	gw2.sendHomeSnapshot(back)
	snap := nextOfType(t, back, "surface_op")
	if raw, _ := snap["item_states"].([]interface{}); len(raw) != 2 {
		t.Fatalf("snapshot after restart: %v", snap["item_states"])
	}
	// The client asks again about the op it never heard back on.
	dup := h.act(back, "m1", "archive", op1)
	wantResult(t, dup, true, protocol.ItemResultDuplicate, "")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gw2.startItemActions(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for h.rows() != "m2,m3" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	stop, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopCancel()
	gw2.stopItemActions(stop)
	if h.rows() != "m2,m3" {
		t.Fatalf("rows after the restart: %s", h.rows())
	}
	var attempts int
	if err := h.db.QueryRow(`SELECT attempts FROM surface_item_actions WHERE op_id = ?`, op1).Scan(&attempts); err != nil || attempts != 2 {
		t.Fatalf("attempts of the entry in flight at the stop: %d %v", attempts, err)
	}
	// Stopped: a new entry stays queued for the next start.
	h.act(back, "m2", "trash", h.opID())
	time.Sleep(30 * time.Millisecond)
	if h.rows() != "m2,m3" {
		t.Fatalf("the stopped worker ran an entry: %s", h.rows())
	}
}

// A lease that ran out is claimed again; a handler that keeps failing is
// tried three times, then the row is marked failed and a new action on it
// is the retry.
func TestListActionLeaseAndFailure(t *testing.T) {
	h := newListHarness(t)
	owner := h.listClient("owner")
	q := h.gw.itemActions.q
	h.gw.itemActions.backoff = func(int) time.Duration { return time.Second }

	op1 := h.opID()
	h.act(owner, "m2", "trash", op1)
	if claimed, _ := q.claimDue(); len(claimed) != 1 {
		t.Fatal("not claimed")
	}
	if n := h.run(); n != 0 {
		t.Fatalf("an entry under lease ran: %d", n)
	}
	h.now = h.now.Add(itemLease + time.Second)
	if n := h.run(); n != 1 || h.rows() != "m1*,m3*" {
		t.Fatalf("after the lease ran out: %d %s", n, h.rows())
	}

	// A handler that keeps failing (here a chain whose tool fails).
	dir := t.TempDir()
	writeTapChain(t, dir, "flaky", "Filer", "")
	h.gw.itemActions.chainsDir = func() string { return dir }
	approveTapChain(t, h.db, dir, "flaky")
	h.gw.itemActions.tools = fakeItemTools{"Filer": {name: "Filer", class: "mail.archive", fail: errors.New("away")}}
	op2 := h.opID()
	h.act(owner, "m3", "remind", op2)
	if _, err := h.db.Exec(`UPDATE surface_item_actions SET tier = 'chain', binding = '{"chain":"flaky"}' WHERE op_id = ?`, op2); err != nil {
		t.Fatal(err)
	}
	drain(owner)
	for i := 1; i <= itemMaxAttempts; i++ {
		h.now = h.now.Add(10 * time.Second)
		if n := h.run(); n != 1 {
			t.Fatalf("attempt %d: ran %d", i, n)
		}
		e, _ := q.get(op2)
		want := surface.ItemQueued
		if i == itemMaxAttempts {
			want = surface.ItemFailed
		}
		if e.State != want || e.Attempts != i {
			t.Fatalf("attempt %d: %+v", i, e)
		}
	}
	var failed map[string]interface{}
	for _, f := range itemFrames(t, owner) {
		if f["op"] == surface.OpItemState {
			failed = f
		}
	}
	st, _ := failed["state"].(map[string]interface{})
	if st["failed"] != "remind" || st["reason"] != itemFailedReason || st["op_id"] != op2 || st["pending"] != nil {
		t.Fatalf("failed state = %v", st)
	}
	// Retry: a new op on the row replaces the failure.
	wantResult(t, h.act(owner, "m3", "remind", h.opID()), true, protocol.ItemResultQueued, "")
	st, _ = itemStateOp(itemFrames(t, owner))["state"].(map[string]interface{})
	if st["failed"] != nil || st["pending"] != "remind" {
		t.Fatalf("state after the retry: %v", st)
	}
}

// Every accepted and refused action is in the policy decision log, by ids
// only: nothing of a row's text.
func TestListActionAudit(t *testing.T) {
	h := newListHarness(t)
	owner := h.listClient("owner")
	owner.setClientName("aegis-ios")
	op := h.opID()
	h.act(owner, "m1", "archive", op)
	h.act(owner, "m1", "archive", op)
	h.act(owner, "m9", "archive", h.opID())
	h.undo(owner, op)
	recs := h.audit.records()
	if len(recs) != 4 {
		t.Fatalf("%d records, want 4: %+v", len(recs), recs)
	}
	raw, _ := json.Marshal(recs)
	for _, want := range []string{"result=queued", "result=duplicate", "result=refused_unknown_item", "result=cancelled",
		"action=undo:archive", "tier=local", "op=" + op, "inbox/rows/m1", itemActionClass} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the records lack %q: %s", want, raw)
		}
	}
	for _, never := range []string{"Acme", "SECRET", "msg-0001"} {
		if strings.Contains(string(raw), never) {
			t.Errorf("the records carry row text %q: %s", never, raw)
		}
	}
	for _, r := range recs {
		if r.Tool != itemActionTool || r.Origin != "tap" {
			t.Errorf("record = %+v", r)
		}
	}
}

// client_hello: surface.list.v1 counts on the owner's home connection only.
func TestClientHelloListCapability(t *testing.T) {
	h := newListHarness(t)
	hello := func(c *Client, caps ...string) {
		h.gw.handleClientHello(c, &protocol.ClientHello{Client: "aegis-test", Capabilities: caps})
	}
	owner := newTestWSClient("owner")
	hello(owner, protocol.CapabilitySurfaceV1, protocol.CapabilitySurfaceHomeV1, protocol.CapabilitySurfaceListV1)
	if !owner.ListCapable() {
		t.Fatal("the owner's home client is not list capable")
	}
	if snap := nextOfType(t, owner, "surface_op"); snap["scope"] != "home" && snap["op"] != surface.OpSnapshot {
		t.Fatalf("first surface op = %v", snap)
	}
	noHome := newTestWSClient("nohome")
	hello(noHome, protocol.CapabilitySurfaceV1, protocol.CapabilitySurfaceListV1)
	guest := newTestWSClient("guest")
	guest.Owner = false
	hello(guest, protocol.CapabilitySurfaceV1, protocol.CapabilitySurfaceHomeV1, protocol.CapabilitySurfaceListV1)
	for _, c := range []*Client{noHome, guest} {
		if c.ListCapable() {
			t.Fatalf("%s is list capable", c.ID)
		}
	}
	// A later hello without it takes it back.
	hello(owner, protocol.CapabilitySurfaceV1, protocol.CapabilitySurfaceHomeV1)
	if owner.ListCapable() {
		t.Fatal("the capability outlived a hello without it")
	}
}

// The gateway restating the tile it stored (the user closes it), which no
// longer has the archived row, is not the source dropping the row: the
// agent's next put with the row still shows it hidden.
func TestListActionRestatedPutSettlesNothing(t *testing.T) {
	h := newListHarness(t)
	owner := h.listClient("owner")
	var node surface.Node
	_ = json.Unmarshal([]byte(listTile), &node)
	scheduled := &surface.Widget{ID: "inbox", Title: "Inbox", Root: node, Refresh: &surface.Refresh{Every: "1d", Instructions: "Read the inbox"}}
	if _, err := h.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: scheduled}); err != nil {
		t.Fatal(err)
	}
	h.act(owner, "m1", "archive", h.opID())
	h.now = h.now.Add(6 * time.Second)
	if h.run(); h.rows() != "m2,m3*" {
		t.Fatalf("rows = %s", h.rows())
	}
	h.gw.handleSurfaceDismiss(owner, &protocol.SurfaceDismiss{Scope: "home", WidgetID: "inbox"})
	if w, ok := h.hub.HomeWidget("inbox"); !ok || !w.Dismissed {
		t.Fatalf("the tile was not closed: %+v %v", w, ok)
	}
	if _, err := h.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: scheduled}); err != nil {
		t.Fatal(err)
	}
	st := h.gw.itemActions.q.statesOf("", "inbox")
	if len(st) != 1 || st[0].ItemID != "m1" || !st[0].Hidden {
		t.Fatalf("states after the agent's put = %+v", st)
	}
}

package gateway

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// What a row says after its action was carried out away from the tile
// (the agent, a chain), and how a refused or failed chain reads on it.

// An action the agent resolves as done on a row that stays in view leaves
// its outcome on the row: the action and the agent's note, on one line.
func TestListAgentDoneLeavesOutcomeOnRow(t *testing.T) {
	h := newAgentHarness(t)
	r := itemResolver{h.gw}
	op := h.opID()
	h.act(h.owner, "m2", "later", op)
	if st := h.overlay("m2"); st.Pending != "later" || st.Done != "" {
		t.Fatalf("waiting = %+v", st)
	}
	drain(h.owner)
	if got, err := r.ResolveItemAction(op, true, "Snoozed\nuntil Monday "+strings.Repeat("x", 300)); err != nil || got != "done" {
		t.Fatalf("resolve = %q, %v", got, err)
	}
	st := h.overlay("m2")
	if st.Done != "later" || st.OpID != op || st.Pending != "" || st.Failed != "" {
		t.Fatalf("resolved = %+v", st)
	}
	if !strings.HasPrefix(st.Note, "Snoozed until Monday") || strings.Contains(st.Note, "\n") || len([]rune(st.Note)) > maxItemAgentReason {
		t.Fatalf("note = %q", st.Note)
	}
	// Clients are told with the op that ends the wait.
	f := itemStateOp(itemFrames(t, h.owner))
	state, _ := f["state"].(map[string]interface{})
	if f == nil || f["item_id"] != "m2" || state["done"] != "later" || state["note"] != st.Note {
		t.Fatalf("item.state = %v", f)
	}
	// And with every later copy of the tile.
	found := false
	for _, s := range h.gw.itemActions.q.statesOf("", "inbox") {
		if s.ItemID == "m2" && s.Done == "later" {
			found = true
		}
	}
	if !found {
		t.Fatal("the outcome is not in the tile's item_states")
	}

	// A new action on the row replaces the outcome.
	again := h.opID()
	wantResult(t, h.act(h.owner, "m2", "star", again), true, protocol.ItemResultQueued, "")
	if st := h.overlay("m2"); st.Done != "" || st.Note != "" || st.Pending != "star" {
		t.Fatalf("after a new action = %+v", st)
	}
}

// The outcome goes after the time a finished action keeps its say, and a
// done with no note still says done.
func TestListAgentOutcomeExpires(t *testing.T) {
	h := newAgentHarness(t)
	r := itemResolver{h.gw}
	op := h.opID()
	h.act(h.owner, "m3", "later", op)
	if _, err := r.ResolveItemAction(op, true, "  "); err != nil {
		t.Fatal(err)
	}
	if st := h.overlay("m3"); st.Done != "later" || st.Note != "" {
		t.Fatalf("resolved without a note = %+v", st)
	}
	h.now = h.now.Add(itemTombstoneTTL - time.Minute)
	h.run()
	if st := h.overlay("m3"); st.Done != "later" {
		t.Fatalf("gone too early: %+v", st)
	}
	drain(h.owner)
	h.now = h.now.Add(2 * time.Minute)
	h.run()
	if st := h.overlay("m3"); !st.Empty() {
		t.Fatalf("still shown: %+v", st)
	}
	if f := itemStateOp(itemFrames(t, h.owner)); f == nil || f["item_id"] != "m3" {
		t.Fatalf("clients were not told the outcome went: %v", f)
	}

	// A failure is not an outcome, and a remove leaves no row to say it on.
	failed, gone := h.opID(), h.opID()
	h.act(h.owner, "m2", "later", failed)
	h.act(h.owner, "m1", "file", gone)
	if _, err := r.ResolveItemAction(failed, false, "No such folder"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ResolveItemAction(gone, true, "Filed"); err != nil {
		t.Fatal(err)
	}
	if st := h.overlay("m2"); st.Done != "" || st.Failed != "later" || st.Reason != "No such folder" {
		t.Fatalf("failed = %+v", st)
	}
	if st := h.overlay("m1"); st.Done != "" || !st.Hidden {
		t.Fatalf("removed = %+v", st)
	}
}

const chainKeepTile = `{"type":"list","id":"rows",
 "actions":[
  {"id":"ping","label":"Ping","undo":false,"chain":"ping-mail"},
  {"id":"read","label":"Read","local":true,"effect":"set","set":{"unread":false}},
  {"id":"note","label":"Note","local":true}],
 "leading":["read","note"],"trailing":["ping"],
 "items":[
  {"id":"m1","title":"Acme Billing","unread":true,"ref":"msg-0001"},
  {"id":"m2","title":"Rex","ref":"msg-0002"}]}`

// A chain the owner approved runs from a row, and a row that stays in view
// says it ran. Local actions leave no such mark: the row shows them itself.
func TestListActionChainRunsFromRowAndSaysSo(t *testing.T) {
	h := newHandlerHarness(t, nil)
	writeTapChain(t, h.dir, "ping-mail", "Filer", "")

	// Before the owner approved it the tile is not even stored.
	var node surface.Node
	if err := json.Unmarshal([]byte(chainKeepTile), &node); err != nil {
		t.Fatal(err)
	}
	if _, err := h.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "inbox", Title: "Inbox", Root: node}}); err == nil {
		t.Fatal("a tile naming an unapproved chain was stored")
	}
	h.approve("ping-mail")
	h.putTile(chainKeepTile)

	op := h.opID()
	wantResult(t, h.act(h.owner, "m2", "ping", op), true, protocol.ItemResultQueued, "")
	if st := h.gw.itemActions.q.stateOf(itemKey{"inbox", "rows", "m2"}); st.Pending != "ping" {
		t.Fatalf("waiting = %+v", st)
	}
	drain(h.owner)
	if n := h.run(); n != 1 || h.filer.count() != 1 {
		t.Fatalf("ran %d, tool calls %d", n, h.filer.count())
	}
	if args := h.filer.calls[0]; args["id"] != "msg-0002" || args["row"] != "m2" || args["op"] != op {
		t.Fatalf("tool args = %v", args)
	}
	st := h.gw.itemActions.q.stateOf(itemKey{"inbox", "rows", "m2"})
	if st.Done != "ping" || st.OpID != op || st.Note != "" || st.Pending != "" {
		t.Fatalf("after the chain = %+v", st)
	}
	f := itemStateOp(itemFrames(t, h.owner))
	if state, _ := f["state"].(map[string]interface{}); f == nil || state["done"] != "ping" {
		t.Fatalf("item.state = %v", f)
	}
	if !h.row("m2").Present {
		t.Fatal("a keep removed its row")
	}

	for _, action := range []string{"read", "note"} {
		wantResult(t, h.act(h.owner, "m1", action, h.opID()), true, protocol.ItemResultQueued, "")
	}
	h.now = h.now.Add(time.Minute)
	for h.run() > 0 {
	}
	if st := h.gw.itemActions.q.stateOf(itemKey{"inbox", "rows", "m1"}); st.Done != "" {
		t.Fatalf("a local action left an outcome: %+v", st)
	}
}

// How a chain that may no longer run reads: a swipe is refused with a code
// that says the owner can cure it, and an action already taken fails on its
// row with a sentence saying the same.
func TestListActionChainRefusalReadsOnRow(t *testing.T) {
	h := newHandlerHarness(t, nil)

	// Taken while approved, revoked before it ran.
	op := h.opID()
	wantResult(t, h.act(h.owner, "m2", "file", op), true, protocol.ItemResultQueued, "")
	h.revoke("file-mail")
	h.run()
	st := h.gw.itemActions.q.stateOf(itemKey{"inbox", "rows", "m2"})
	if st.Failed != "file" || st.Reason != itemChainGateReason || st.Hidden || st.OpID != op {
		t.Fatalf("after the gate stopped it = %+v", st)
	}
	if h.filer.count() != 0 || !h.row("m2").Present {
		t.Fatal("a revoked chain ran")
	}

	// A new swipe is refused at the door, for both ways an approval is lost.
	h.refused("m1", "file", protocol.ItemCodeNeedsApproval)
	h.approve("file-mail")
	writeTapChain(t, h.dir, "file-mail", "Filer", "skip")
	h.refused("m1", "file", protocol.ItemCodeNeedsApproval)

	// Approved as it now stands, the Retry on the failed row goes through.
	h.approve("file-mail")
	wantResult(t, h.act(h.owner, "m2", "file", h.opID()), true, protocol.ItemResultQueued, "")
	h.run()
	if h.filer.count() != 1 || h.row("m2").Present {
		t.Fatalf("the retry did not run: calls %d", h.filer.count())
	}
}

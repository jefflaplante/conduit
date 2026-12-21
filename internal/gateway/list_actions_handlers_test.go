package gateway

import (
	"conduit/internal/tapchain"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/database"
	"conduit/internal/hoststat"
	"conduit/internal/policy"
	"conduit/internal/protocol"
	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

const handlerTile = `{"type":"stack","children":[{"type":"list","id":"rows",
 "actions":[
  {"id":"lamp","label":"Lamp","undo":false,"effect":"set","set":{"flagged":true},
   "mqtt":{"topic":"home/office/{{item.id}}/set","payload":"{\"ref\":\"{{item.ref}}\",\"op\":\"{{op_id}}\"}"}},
  {"id":"fan","label":"Fan","undo":false,"mqtt":{"topic":"home/attic/fan/set","payload":"ON"}},
  {"id":"file","label":"File","undo":false,"effect":"remove","chain":"file-mail"}],
 "leading":["lamp","fan"],"trailing":["file"],
 "items":[
  {"id":"m1","title":"Acme Billing","ref":"msg-0001"},
  {"id":"m2","title":"Rex","ref":"msg-0002"},
  {"id":"m3","title":"projects.alpha","ref":"msg-0003"}]}]}`

// fakeItemTool is a tool a chain step runs. It classifies itself for the
// tool policy.
type fakeItemTool struct {
	mu    sync.Mutex
	name  string
	class string
	fail  error
	block bool // wait for the context to end
	calls []map[string]interface{}
}

func (f *fakeItemTool) Name() string                       { return f.name }
func (f *fakeItemTool) Description() string                { return "" }
func (f *fakeItemTool) Parameters() map[string]interface{} { return nil }
func (f *fakeItemTool) ClassifyActions(_ context.Context, args map[string]interface{}) []policy.Action {
	target, _ := args["id"].(string)
	return []policy.Action{{Class: f.class, Target: target}}
}

func (f *fakeItemTool) Execute(ctx context.Context, args map[string]interface{}) (*types.ToolResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, args)
	fail, block := f.fail, f.block
	f.mu.Unlock()
	if block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if fail != nil {
		return &types.ToolResult{Success: false, Error: fail.Error()}, nil
	}
	return &types.ToolResult{Success: true, Content: "ok"}, nil
}

func (f *fakeItemTool) set(mut func(*fakeItemTool)) {
	f.mu.Lock()
	mut(f)
	f.mu.Unlock()
}

func (f *fakeItemTool) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type fakeItemTools map[string]*fakeItemTool

func (f fakeItemTools) GetAvailableTools() map[string]types.Tool {
	out := map[string]types.Tool{}
	for n, t := range f {
		out[n] = t
	}
	return out
}

func (f fakeItemTools) ExecuteTool(ctx context.Context, name string, args map[string]interface{}) (*types.ToolResult, error) {
	t, ok := f[name]
	if !ok {
		return nil, errors.New("no such tool")
	}
	return t.Execute(ctx, args)
}

// handlerHarness is a list harness whose tile has an mqtt and a chain
// action, over a fake broker, a chains directory and fake tools.
type handlerHarness struct {
	*listHarness
	mqtt  *fakeMQTT
	filer *fakeItemTool
	tools fakeItemTools
	dir   string
	owner *Client
}

func writeTapChain(t *testing.T, dir, name, tool, onError string) {
	t.Helper()
	doc := map[string]interface{}{
		"name": name, "description": "synthetic",
		"variables": []interface{}{map[string]interface{}{"name": "item_id"}, map[string]interface{}{"name": "ref"}, map[string]interface{}{"name": "op_id"}},
		"steps": []interface{}{map[string]interface{}{"id": "s1", "tool_name": tool, "on_error": onError,
			"params": map[string]interface{}{"id": "{{ref}}", "row": "{{item_id}}", "op": "{{op_id}}"}}},
	}
	raw, _ := json.Marshal(doc)
	if err := os.WriteFile(filepath.Join(dir, name+".json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// newHandlerHarness builds it; classes is the tool policy table.
func newHandlerHarness(t *testing.T, classes map[string]string) *handlerHarness {
	t.Helper()
	h := &handlerHarness{listHarness: newListHarness(t), dir: t.TempDir()}
	h.mqtt = &fakeMQTT{st: types.MQTTServiceStatus{Connected: true, PublishAllowed: true, QoS: 1,
		ApprovalExemptTopics: []string{"home/office/+/set"}}}
	h.filer = &fakeItemTool{name: "Filer", class: "mail.archive"}
	h.tools = fakeItemTools{"Filer": h.filer, "Chain": {name: "Chain", class: "chain.run"}}
	ia := &h.gw.itemActions
	ia.chainsDir = func() string { return h.dir }
	ia.tools = h.tools
	ia.backoff = func(int) time.Duration { return time.Second }
	h.gw.actionMQTT.svc = h.mqtt
	h.gw.actionMQTT.audit = policy.New(config.ToolPolicyConfig{Classes: classes}.Resolve(nil), h.audit)
	writeTapChain(t, h.dir, "file-mail", "Filer", "")
	h.approve("file-mail")
	h.putTile(handlerTile)
	h.owner = h.listClient("owner")
	return h
}

func (h *handlerHarness) queued() (n int) {
	h.t.Helper()
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM surface_item_actions`).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

// refused acts and wants the action refused with code and nothing queued.
func (h *handlerHarness) refused(item, action, code string) {
	h.t.Helper()
	before := h.queued()
	wantResult(h.t, h.act(h.owner, item, action, h.opID()), false, "", code)
	if h.queued() != before {
		h.t.Fatalf("a refused %s was queued", action)
	}
}

func (h *handlerHarness) row(item string) surface.ListRow {
	w, _ := h.hub.HomeWidget("inbox")
	return surface.ListRowOf(w.Root, "rows", item)
}

// An mqtt action publishes once, with the row filled in, then applies its
// effect; the audit names the topic and never the payload.
func TestListActionMQTTPublishes(t *testing.T) {
	h := newHandlerHarness(t, nil)
	op := h.opID()
	wantResult(t, h.act(h.owner, "m1", "lamp", op), true, protocol.ItemResultQueued, "")
	if len(h.mqtt.published()) != 0 {
		t.Fatal("published before the worker ran")
	}
	if n := h.run(); n != 1 {
		t.Fatalf("ran %d", n)
	}
	pubs := h.mqtt.published()
	if len(pubs) != 1 || pubs[0].topic != "home/office/m1/set" || pubs[0].payload != `{"ref":"msg-0001","op":"`+op+`"}` || pubs[0].qos != 1 || pubs[0].retained {
		t.Fatalf("publishes = %+v", pubs)
	}
	if e, _ := h.gw.itemActions.q.get(op); e.State != surface.ItemDone || e.Tier != itemTierMQTT {
		t.Fatalf("entry = %+v", e)
	}
	if !h.row("m1").Flags["flagged"] {
		t.Fatal("the effect was not written into the tile")
	}
	var published bool
	for _, r := range h.audit.records() {
		if strings.Contains(r.Purpose, "msg-0001") {
			t.Fatalf("the audit holds the payload: %q", r.Purpose)
		}
		if r.Class == directPublishClass && strings.Contains(r.Purpose, "result=published") {
			published = r.Target == "home/office/m1/set" && r.Origin == itemOrigin && !r.Interactive
		}
	}
	if !published {
		t.Fatalf("no audit record of the publish: %+v", h.audit.records())
	}
	// The same op again is a duplicate and publishes nothing more.
	h.act(h.owner, "m1", "lamp", op)
	h.run()
	if len(h.mqtt.published()) != 1 {
		t.Fatal("a duplicate op published again")
	}
}

// Every rule of the direct publish refuses the action when it arrives:
// nothing is queued, nothing is published, and there is no turn.
func TestListActionMQTTRefusedAtTheDoor(t *testing.T) {
	for _, tc := range []struct {
		name    string
		classes map[string]string
		setup   func(h *handlerHarness)
		action  string
		code    string
	}{
		{"topic needs approval", nil, nil, "fan", protocol.ItemCodeNotAllowed},
		{"publishing off", nil, func(h *handlerHarness) {
			h.mqtt.set(func(st *types.MQTTServiceStatus) { st.PublishAllowed = false })
		}, "lamp", protocol.ItemCodeNotAllowed},
		{"settings unknown", nil, func(h *handlerHarness) {
			h.mqtt.set(func(st *types.MQTTServiceStatus) { *st = types.MQTTServiceStatus{Connected: true} })
		}, "lamp", protocol.ItemCodeNotAllowed},
		{"no mqtt service", nil, func(h *handlerHarness) { h.gw.actionMQTT.svc = nil }, "lamp", protocol.ItemCodeNotAllowed},
		{"policy deny", map[string]string{directPublishClass: "deny"}, nil, "lamp", protocol.ItemCodeNotAllowed},
		{"policy ask", map[string]string{directPublishClass: "ask"}, nil, "lamp", protocol.ItemCodeNotAllowed},
		{"broker down", nil, func(h *handlerHarness) {
			h.mqtt.set(func(st *types.MQTTServiceStatus) { st.Connected = false })
		}, "lamp", protocol.ItemCodeUnavailable},
		{"guard", nil, func(h *handlerHarness) {
			h.gw.actionMQTT.guard = func(string, []byte) error { return errors.New("guarded") }
		}, "lamp", protocol.ItemCodeNotAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHandlerHarness(t, tc.classes)
			if tc.setup != nil {
				tc.setup(h)
			}
			h.refused("m1", tc.action, tc.code)
			h.run()
			if len(h.mqtt.published()) != 0 {
				t.Fatal("published")
			}
			if h.row("m1").Flags["flagged"] {
				t.Fatal("the tile changed")
			}
		})
	}

	// The rate limit of the topic: the burst passes, the next is refused.
	h := newHandlerHarness(t, nil)
	limited := false
	for i := 0; i < directPerTopicBurst+1; i++ {
		res := h.act(h.owner, "m1", "lamp", h.opID())
		if ok, _ := res["ok"].(bool); !ok {
			wantResult(t, res, false, "", protocol.ItemCodeRateLimited)
			limited = true
			break
		}
		h.run()
	}
	if !limited {
		t.Fatal("the topic's rate limit never refused")
	}
}

// What changes between the swipe and the run is judged again, and a
// publish that fails is not sent a second time.
func TestListActionMQTTFailsWithoutRetry(t *testing.T) {
	h := newHandlerHarness(t, nil)
	op := h.opID()
	wantResult(t, h.act(h.owner, "m1", "lamp", op), true, protocol.ItemResultQueued, "")
	h.mqtt.mu.Lock()
	h.mqtt.err = errors.New("broker did not confirm")
	h.mqtt.mu.Unlock()
	drain(h.owner)
	h.run()
	e, _ := h.gw.itemActions.q.get(op)
	if e.State != surface.ItemFailed || e.Attempts != 1 {
		t.Fatalf("entry after a failed publish = %+v", e)
	}
	st, _ := itemStateOp(itemFrames(t, h.owner))["state"].(map[string]interface{})
	if st["failed"] != "lamp" || st["pending"] != nil {
		t.Fatalf("row state = %v", st)
	}
	if h.row("m1").Flags["flagged"] {
		t.Fatal("the effect of a failed publish was applied")
	}
	h.now = h.now.Add(time.Hour)
	if n := h.run(); n != 0 {
		t.Fatalf("a failed publish ran again: %d", n)
	}

	// The owner turned publishing off after the swipe.
	h.mqtt.mu.Lock()
	h.mqtt.err = nil
	h.mqtt.mu.Unlock()
	op2 := h.opID()
	wantResult(t, h.act(h.owner, "m2", "lamp", op2), true, protocol.ItemResultQueued, "")
	h.mqtt.set(func(st *types.MQTTServiceStatus) { st.PublishAllowed = false })
	h.run()
	if e, _ := h.gw.itemActions.q.get(op2); e.State != surface.ItemFailed || len(h.mqtt.published()) != 0 {
		t.Fatalf("entry = %+v, publishes = %+v", e, h.mqtt.published())
	}
}

// A chain action runs the listed chain with the row's variables, then
// applies its effect.
func TestListActionChainRuns(t *testing.T) {
	h := newHandlerHarness(t, nil)
	op := h.opID()
	wantResult(t, h.act(h.owner, "m2", "file", op), true, protocol.ItemResultQueued, "")
	if n := h.run(); n != 1 || h.filer.count() != 1 {
		t.Fatalf("ran %d, tool calls %d", n, h.filer.count())
	}
	args := h.filer.calls[0]
	if args["id"] != "msg-0002" || args["row"] != "m2" || args["op"] != op {
		t.Fatalf("tool args = %v", args)
	}
	if e, _ := h.gw.itemActions.q.get(op); e.State != surface.ItemDone || e.Tier != itemTierChain {
		t.Fatalf("entry = %+v", e)
	}
	if h.row("m2").Present {
		t.Fatal("the row was not removed from the stored tile")
	}
}

// A chain is accepted only while the owner lists it and it can be run.
func TestListActionChainRefusedAtTheDoor(t *testing.T) {
	h := newHandlerHarness(t, nil)

	// Not on the list: a put is refused, naming the config key.
	other := strings.Replace(handlerTile, `"chain":"file-mail"`, `"chain":"purge-all"`, 1)
	var node surface.Node
	if err := json.Unmarshal([]byte(other), &node); err != nil {
		t.Fatal(err)
	}
	_, err := h.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "other", Title: "Other", Root: node}})
	if err == nil || !strings.Contains(err.Error(), "may not be run by a tap") || !strings.Contains(err.Error(), "purge-all") {
		t.Fatalf("put with an unlisted chain: %v", err)
	}
	if _, ok := h.hub.HomeWidget("other"); ok {
		t.Fatal("the refused tile was stored")
	}

	// Taken off the list after the tile was saved.
	h.revoke("file-mail")
	h.refused("m1", "file", protocol.ItemCodeNeedsApproval)
	h.approve("file-mail")

	// The chain file is gone, names a tool that does not exist, or runs
	// another chain.
	if err := os.Remove(filepath.Join(h.dir, "file-mail.json")); err != nil {
		t.Fatal(err)
	}
	h.refused("m1", "file", protocol.ItemCodeUnavailable)
	writeTapChain(t, h.dir, "file-mail", "Nothing", "")
	h.refused("m1", "file", protocol.ItemCodeUnavailable)
	writeTapChain(t, h.dir, "file-mail", "Chain", "")
	h.refused("m1", "file", protocol.ItemCodeUnavailable)

	h.run()
	if h.filer.count() != 0 || !h.row("m1").Present {
		t.Fatal("a refused chain ran")
	}
}

// A step the tool policy does not allow fails the action at once, with
// the tool never run, whatever the step's on_error says.
func TestListActionChainPolicyStopsIt(t *testing.T) {
	for _, tc := range []struct{ decision, onError string }{
		{"deny", ""}, {"ask", ""}, {"deny", "skip"}, {"deny", "retry"},
	} {
		t.Run(tc.decision+"_"+tc.onError, func(t *testing.T) {
			h := newHandlerHarness(t, map[string]string{"mail.archive": tc.decision})
			writeTapChain(t, h.dir, "file-mail", "Filer", tc.onError)
			h.approve("file-mail")
			op := h.opID()
			wantResult(t, h.act(h.owner, "m1", "file", op), true, protocol.ItemResultQueued, "")
			h.run()
			e, _ := h.gw.itemActions.q.get(op)
			if e.State != surface.ItemFailed || e.Attempts != 1 || !strings.Contains(e.Error, "tool policy") {
				t.Fatalf("entry = %+v", e)
			}
			if h.filer.count() != 0 || !h.row("m1").Present {
				t.Fatal("the refused step ran or the row was removed")
			}
			var seen bool
			for _, r := range h.audit.records() {
				if r.Class == "mail.archive" && r.Origin == itemOrigin && !r.Interactive && r.Decision != policy.Allow {
					seen = true
				}
			}
			if !seen {
				t.Fatalf("no audit record of the refused step: %+v", h.audit.records())
			}
		})
	}

	// Taken off the list between the swipe and the run.
	h := newHandlerHarness(t, nil)
	op := h.opID()
	wantResult(t, h.act(h.owner, "m1", "file", op), true, protocol.ItemResultQueued, "")
	h.revoke("file-mail")
	h.run()
	if e, _ := h.gw.itemActions.q.get(op); e.State != surface.ItemFailed || e.Attempts != 1 || h.filer.count() != 0 {
		t.Fatalf("entry = %+v, calls = %d", e, h.filer.count())
	}
}

// A step that fails is tried again with the chain, three attempts in all;
// then the row is marked failed with its waiting look gone, and the retry
// from the row is a new action that can succeed.
func TestListActionChainRetriesThenFails(t *testing.T) {
	h := newHandlerHarness(t, nil)
	h.filer.set(func(f *fakeItemTool) { f.fail = errors.New("mail server away") })
	op := h.opID()
	wantResult(t, h.act(h.owner, "m3", "file", op), true, protocol.ItemResultQueued, "")
	drain(h.owner)
	for i := 1; i <= itemMaxAttempts; i++ {
		h.now = h.now.Add(10 * time.Second)
		if n := h.run(); n != 1 {
			t.Fatalf("attempt %d: ran %d", i, n)
		}
		e, _ := h.gw.itemActions.q.get(op)
		want := surface.ItemQueued
		if i == itemMaxAttempts {
			want = surface.ItemFailed
		}
		if e.State != want || e.Attempts != i {
			t.Fatalf("attempt %d: %+v", i, e)
		}
	}
	if h.filer.count() != itemMaxAttempts || !h.row("m3").Present {
		t.Fatalf("calls = %d, row present = %v", h.filer.count(), h.row("m3").Present)
	}
	var st map[string]interface{}
	for _, f := range itemFrames(t, h.owner) {
		if f["op"] == surface.OpItemState {
			st, _ = f["state"].(map[string]interface{})
		}
	}
	if st["failed"] != "file" || st["pending"] != nil || st["op_id"] != op {
		t.Fatalf("row state after the last attempt = %v", st)
	}

	// Retry.
	h.filer.set(func(f *fakeItemTool) { f.fail = nil })
	op2 := h.opID()
	wantResult(t, h.act(h.owner, "m3", "file", op2), true, protocol.ItemResultQueued, "")
	st, _ = itemStateOp(itemFrames(t, h.owner))["state"].(map[string]interface{})
	if st["failed"] != nil || st["hidden"] != true {
		t.Fatalf("row state after the retry = %v", st)
	}
	h.run()
	if e, _ := h.gw.itemActions.q.get(op2); e.State != surface.ItemDone || h.row("m3").Present {
		t.Fatalf("retry entry = %+v, row present = %v", e, h.row("m3").Present)
	}
}

// A step that does not return is cut off at its time limit.
func TestListActionChainStepTimeout(t *testing.T) {
	h := newHandlerHarness(t, nil)
	h.filer.set(func(f *fakeItemTool) { f.block = true })
	h.gw.itemActions.stepTimeout = 20 * time.Millisecond
	op := h.opID()
	wantResult(t, h.act(h.owner, "m1", "file", op), true, protocol.ItemResultQueued, "")
	done := make(chan struct{})
	go func() { h.run(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the step was not cut off")
	}
	if e, _ := h.gw.itemActions.q.get(op); e.State != surface.ItemQueued || e.Attempts != 1 || e.Error == "" {
		t.Fatalf("entry = %+v", e)
	}
}

// The list_actions check of /api/status: counts and ages, never a row.
func TestListActionsStatusCheck(t *testing.T) {
	h := newHandlerHarness(t, nil)
	check := func() hoststat.Check {
		c, ok := h.gw.itemActionsCheck(h.now)
		if !ok || c.Name != "list_actions" {
			t.Fatalf("check = %+v, %v", c, ok)
		}
		for _, secret := range []string{"m1", "m2", "m3", "inbox", "file", "msg-000", "Acme"} {
			if strings.Contains(c.Detail, secret) {
				t.Fatalf("the detail names %q: %s", secret, c.Detail)
			}
		}
		return c
	}
	if c := check(); c.State != hoststat.OK {
		t.Fatalf("empty queue: %+v", c)
	}
	h.filer.set(func(f *fakeItemTool) { f.fail = errors.New("away") })
	h.act(h.owner, "m1", "file", h.opID())
	if c := check(); c.State != hoststat.OK || !strings.Contains(c.Detail, "1 waiting") {
		t.Fatalf("fresh entry: %+v", c)
	}
	h.now = h.now.Add(itemQueuedWarnAge + time.Minute)
	if c := check(); c.State != hoststat.Warn || !strings.Contains(c.Detail, "oldest waiting") {
		t.Fatalf("old entry: %+v", c)
	}
	for i := 0; i < itemMaxAttempts; i++ {
		h.run()
		h.now = h.now.Add(10 * time.Second)
	}
	if c := check(); c.State != hoststat.Crit || !strings.Contains(c.Detail, "1 failed") {
		t.Fatalf("failed entry: %+v", c)
	}

	// A worker that makes no passes.
	h2 := newHandlerHarness(t, nil)
	ia := &h2.gw.itemActions
	ia.mu.Lock()
	ia.cancel, ia.startedAt = func() {}, h2.now
	ia.mu.Unlock()
	defer func() { ia.mu.Lock(); ia.cancel = nil; ia.mu.Unlock() }()
	ia.lastPass.Store(h2.now.UnixNano())
	if c, _ := h2.gw.itemActionsCheck(h2.now.Add(time.Minute)); c.State != hoststat.OK {
		t.Fatalf("a worker that just passed: %+v", c)
	}
	if c, _ := h2.gw.itemActionsCheck(h2.now.Add(itemStalledAfter + time.Minute)); c.State != hoststat.Crit || !strings.Contains(c.Detail, "stalled") {
		t.Fatalf("a stalled worker: %+v", c)
	}

	// No queue, no check.
	gw, _, _ := newTestGatewayWithRouter(t)
	if _, ok := gw.itemActionsCheck(time.Now()); ok {
		t.Fatal("a gateway with no queue has the check")
	}
}

// list_actions_retention deletes finished entries past seven days, only
// when applied, and never one that is still waiting.
func TestListActionsRetention(t *testing.T) {
	h := newHandlerHarness(t, nil)
	now := time.Now().UTC()
	add := func(op, state string, enqueued time.Time, finished *time.Time) {
		var fin interface{}
		if finished != nil {
			fin = database.FormatStoredTime(*finished)
		}
		if _, err := h.db.Exec(`INSERT INTO surface_item_actions
			(op_id, widget_id, node_id, item_id, action, tier, effect, state, enqueued_at, not_before, finished_at)
			VALUES (?, 'inbox', 'rows', 'm1', 'file', 'chain', 'remove', ?, ?, ?, ?)`,
			op, state, database.FormatStoredTime(enqueued), database.FormatStoredTime(enqueued), fin); err != nil {
			t.Fatal(err)
		}
	}
	old, recent := now.AddDate(0, 0, -8), now.AddDate(0, 0, -1)
	add("old-done", "done", old, &old)
	add("old-failed", "failed", old, &old)
	add("recent-done", "done", recent, &recent)
	add("old-waiting", "queued", now.AddDate(0, 0, -30), nil)

	if res := h.gw.sweepListActions(context.Background(), true); !res.OK || res.Removed != 0 || h.queued() != 4 || !strings.Contains(res.Summary, "would delete 2") {
		t.Fatalf("dry run = %+v, rows %d", res, h.queued())
	}
	res := h.gw.sweepListActions(context.Background(), false)
	if !res.OK || res.Removed != 2 || h.queued() != 2 {
		t.Fatalf("apply = %+v, rows %d", res, h.queued())
	}
	for _, op := range []string{"recent-done", "old-waiting"} {
		if e, _ := h.gw.itemActions.q.get(op); e == nil {
			t.Fatalf("%s was deleted", op)
		}
	}
}

// approveTapChain records the owner's approval of the chain file as it
// is now.
func approveTapChain(t *testing.T, db *sql.DB, dir, name string) {
	t.Helper()
	_, sum, err := tapchain.Load(dir, name)
	if err != nil {
		t.Fatal(err)
	}
	if err := tapchain.Approve(db, name, sum, tapchain.HowCLI, time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
}

func (h *handlerHarness) approve(name string) {
	h.t.Helper()
	approveTapChain(h.t, h.db, h.dir, name)
}

func (h *handlerHarness) revoke(name string) {
	h.t.Helper()
	if _, err := tapchain.Revoke(h.db, name); err != nil {
		h.t.Fatal(err)
	}
}

// The hub a real gateway builds has the chain gate: a tile naming a chain
// whose content the owner approved is written, any other is refused, and
// a name in the old config list is not enough. (The harness above installs
// the gate by hand, which once hid a start-up order mistake.)
func TestInitSurfaceInstallsTapChains(t *testing.T) {
	gw, _, _ := newTestGatewayWithRouter(t)
	cfg := *gw.config
	cfg.Surface.Enabled = true
	cfg.Surface.List.TapChains = []string{"file-mail", "listed-only"}
	gw.config = &cfg
	hub := gw.initSurface(&cfg)
	if hub == nil {
		t.Fatal("no hub")
	}
	dir := t.TempDir()
	gw.itemActions.chainsDir = func() string { return dir }
	gw.itemActions.tools = fakeItemTools{"Filer": {name: "Filer", class: "mail.archive"}}
	writeTapChain(t, dir, "file-mail", "Filer", "")
	writeTapChain(t, dir, "listed-only", "Filer", "")
	approveTapChain(t, gw.itemDB(), dir, "file-mail")
	put := func(chain string) error {
		var node surface.Node
		raw := strings.Replace(handlerTile, `"chain":"file-mail"`, `"chain":"`+chain+`"`, 1)
		if err := json.Unmarshal([]byte(raw), &node); err != nil {
			t.Fatal(err)
		}
		_, err := hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "inbox", Title: "Inbox", Root: node}})
		return err
	}
	if err := put("file-mail"); err != nil {
		t.Fatalf("an approved chain was refused: %v", err)
	}
	if err := put("listed-only"); err == nil || !strings.Contains(err.Error(), "has not approved") {
		t.Fatalf("a chain named only in the config: %v", err)
	}
	if err := put("purge-all"); err == nil || !strings.Contains(err.Error(), "may not be run by a tap") {
		t.Fatalf("a chain with no file: %v", err)
	}
}

// The gate binds an approval to the chain's content: an edited file is
// refused when a tile is put, when a swipe arrives and when a queued swipe
// runs, with a reason the owner can act on, until it is approved again.
func TestTapChainPinnedToContent(t *testing.T) {
	h := newHandlerHarness(t, nil)
	put := func() error {
		var node surface.Node
		if err := json.Unmarshal([]byte(handlerTile), &node); err != nil {
			t.Fatal(err)
		}
		_, err := h.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "again", Title: "Again", Root: node}})
		return err
	}
	if err := put(); err != nil {
		t.Fatalf("approved content: %v", err)
	}
	// A swipe is queued, then the file is edited before it runs.
	op := h.opID()
	wantResult(t, h.act(h.owner, "m1", "file", op), true, protocol.ItemResultQueued, "")
	edited := `{"name":"file-mail","description":"synthetic","variables":[{"name":"item_id"},{"name":"ref"},{"name":"op_id"}],
		"steps":[{"id":"s1","tool_name":"Filer","params":{"id":"{{ref}}","row":"{{item_id}}","op":"{{op_id}}","also":"everything"}}]}`
	if err := os.WriteFile(filepath.Join(h.dir, "file-mail.json"), []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(10 * time.Second)
	h.run()
	e, _ := h.gw.itemActions.q.get(op)
	if e.State != surface.ItemFailed || e.Attempts != 1 || h.filer.count() != 0 || !strings.Contains(e.Error, "changed since the owner approved") {
		t.Fatalf("entry = %+v, calls = %d", e, h.filer.count())
	}
	if got := e.overlay().Reason; got != itemChainGateReason {
		t.Fatalf("reason shown = %q", got)
	}
	// Swipe arrival and put are refused the same way.
	h.refused("m2", "file", protocol.ItemCodeNeedsApproval)
	if err := put(); err == nil || !strings.Contains(err.Error(), "changed since the owner approved") {
		t.Fatalf("put after the edit: %v", err)
	}
	// A restated tile (the gateway's own rewrite) is never re-judged.
	// Approved again, with the new content, it runs.
	h.approve("file-mail")
	if err := put(); err != nil {
		t.Fatalf("after a new approval: %v", err)
	}
	op2 := h.opID()
	wantResult(t, h.act(h.owner, "m2", "file", op2), true, protocol.ItemResultQueued, "")
	h.now = h.now.Add(10 * time.Second)
	h.run()
	if e, _ := h.gw.itemActions.q.get(op2); e.State != surface.ItemDone || h.filer.count() != 1 {
		t.Fatalf("after approval: entry = %+v, calls = %d", e, h.filer.count())
	}
}

// ownerOnlyTool is a plugin tool whose manifest leaves taps out.
type ownerOnlyTool struct{ calls int }

func (*ownerOnlyTool) Name() string        { return "todo_clear" }
func (*ownerOnlyTool) Description() string { return "Clear the list." }
func (*ownerOnlyTool) Parameters() map[string]interface{} {
	return map[string]interface{}{"type": "object"}
}
func (t *ownerOnlyTool) Execute(context.Context, map[string]interface{}) (*types.ToolResult, error) {
	t.calls++
	return &types.ToolResult{Success: false, Error: "todo_clear may not be called from origin tap"}, nil
}
func (*ownerOnlyTool) AllowsOrigin(o string) bool { return o == "cli" }

type oneToolRegistry struct{ tool types.Tool }

func (r oneToolRegistry) GetAvailableTools() map[string]types.Tool {
	return map[string]types.Tool{r.tool.Name(): r.tool}
}
func (r oneToolRegistry) ExecuteTool(ctx context.Context, _ string, args map[string]interface{}) (*types.ToolResult, error) {
	return r.tool.Execute(ctx, args)
}

// A chain step on a plugin tool that taps may not call is refused before
// it runs and fails the action for good: retrying could never succeed and
// would only run the chain's earlier steps again.
func TestTapChainStepOriginRefusedForGood(t *testing.T) {
	tool := &ownerOnlyTool{}
	x := &tapChainExec{reg: oneToolRegistry{tool}, ctx: itemRunContext(context.Background())}
	if _, err := x.ExecuteTool("todo_clear", nil); err == nil || x.refused == nil {
		t.Fatalf("err = %v, refused = %v", err, x.refused)
	}
	if tool.calls != 0 {
		t.Fatal("the refused step ran")
	}
	if !strings.Contains(x.refused.Error(), "may not be called from a tap") {
		t.Errorf("refusal = %v", x.refused)
	}
}

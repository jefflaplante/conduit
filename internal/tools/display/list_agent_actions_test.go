package display

import (
	"fmt"
	"strings"
	"testing"

	"conduit/internal/approval"
	"conduit/internal/principal"
	"conduit/internal/surface"
)

// fakeResolver is the row action queue as the Widget tool sees it.
type fakeResolver struct {
	pending  []surface.PendingItemAction
	resolved []string
}

func (r *fakeResolver) PendingItemActions(widgetID string) ([]surface.PendingItemAction, error) {
	var out []surface.PendingItemAction
	for _, p := range r.pending {
		if widgetID == "" || p.WidgetID == widgetID {
			out = append(out, p)
		}
	}
	return out, nil
}

func (r *fakeResolver) ResolveItemAction(opID string, done bool, reason string) (string, error) {
	for _, p := range r.pending {
		if p.OpID == opID {
			r.resolved = append(r.resolved, fmt.Sprintf("%s %v %s", opID, done, reason))
			if done {
				return "done", nil
			}
			return "failed", nil
		}
	}
	return "", fmt.Errorf("no row action has op_id %q", opID)
}

func TestWidgetPendingAndResolve(t *testing.T) {
	widget, hub, _ := shareTools(t)
	r := &fakeResolver{pending: []surface.PendingItemAction{
		{OpID: "op-1", WidgetID: "inbox", NodeID: "rows", ItemID: "t1", Ref: "msg-0001", Action: "file", Effect: "remove", Urgency: "now", At: "2026-01-01T09:41:00Z"},
		{OpID: "op-2", WidgetID: "tasks", NodeID: "rows", ItemID: "t9", Action: "done", Effect: "remove", Urgency: "soon", At: "2026-01-01T09:42:00Z"},
	}}
	hub.SetItemActionResolver(r)
	owner := principal.With(approval.WithInteractiveOrigin(sessionCtx(), approval.Origin{Source: "test"}), principal.Owner)
	cron := principal.With(approval.WithNonInteractive(sessionCtx(), "cron"), principal.Owner)
	wake := principal.With(approval.WithNonInteractive(sessionCtx(), "wake"), principal.Owner)
	rex, _ := principal.Member("m_rex")
	member := principal.WithHome(principal.With(approval.WithInteractiveOrigin(sessionCtx(), approval.Origin{Source: "test"}), rex), true)

	res, _ := widget.Execute(owner, map[string]interface{}{"action": "pending", "id": "inbox"})
	if !res.Success || !strings.Contains(res.Content, `"op_id":"op-1"`) || strings.Contains(res.Content, "op-2") || !strings.Contains(res.Content, `"ref":"msg-0001"`) {
		t.Fatalf("pending inbox = %+v", res)
	}
	res, _ = widget.Execute(cron, map[string]interface{}{"action": "pending"})
	if !res.Success || !strings.Contains(res.Content, "op-1") || !strings.Contains(res.Content, "op-2") {
		t.Fatalf("pending all = %+v", res)
	}

	results := []interface{}{
		map[string]interface{}{"op_id": "op-1", "status": "done"},
		map[string]interface{}{"op_id": "op-2", "status": "failed", "reason": "Needs your approval: ask me in chat"},
		map[string]interface{}{"op_id": "op-3", "status": "done"},
		map[string]interface{}{"op_id": "op-2", "status": "failed"},
		map[string]interface{}{"op_id": "op-1", "status": "maybe"},
	}
	res, _ = widget.Execute(cron, map[string]interface{}{"action": "resolve", "results": results})
	if !res.Success {
		t.Fatalf("resolve = %+v", res)
	}
	for _, want := range []string{"op-1: done", "op-2: failed", `op-3: no row action has op_id "op-3"`, "op-2: a failed action needs a reason", `op-1: status must be`} {
		if !strings.Contains(res.Content, want) {
			t.Errorf("resolve lacks %q:\n%s", want, res.Content)
		}
	}
	if len(r.resolved) != 2 || r.resolved[0] != "op-1 true " || r.resolved[1] != "op-2 false Needs your approval: ask me in chat" {
		t.Fatalf("resolved = %q", r.resolved)
	}

	// Nothing valid in the call is a failure the agent sees as one.
	res, _ = widget.Execute(owner, map[string]interface{}{"action": "resolve", "results": []interface{}{map[string]interface{}{"op_id": "nope", "status": "done"}}})
	if res.Success {
		t.Fatalf("an all-unknown resolve succeeded: %+v", res)
	}
	res, _ = widget.Execute(owner, map[string]interface{}{"action": "resolve"})
	if res.Success {
		t.Fatalf("resolve without results succeeded: %+v", res)
	}

	// A member's turn, and an owner turn that may not write the home
	// screen (a wake), resolve nothing.
	before := len(r.resolved)
	for name, args := range map[string]map[string]interface{}{
		"pending": {"action": "pending"},
		"resolve": {"action": "resolve", "results": results[:1]},
	} {
		if res, _ := widget.Execute(member, args); res.Success || strings.Contains(res.Content, "op-1") {
			t.Errorf("a member's %s = %+v", name, res)
		}
	}
	if res, _ := widget.Execute(wake, map[string]interface{}{"action": "resolve", "results": results[:1]}); res.Success {
		t.Errorf("a wake turn resolved: %+v", res)
	}
	if len(r.resolved) != before {
		t.Fatalf("a refused turn resolved something: %q", r.resolved)
	}

	hub.SetItemActionResolver(nil)
	if res, _ := widget.Execute(owner, map[string]interface{}{"action": "pending"}); res.Success {
		t.Fatalf("pending with no queue = %+v", res)
	}
}

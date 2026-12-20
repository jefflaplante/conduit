package display

import (
	"strings"
	"testing"

	"conduit/internal/surface"
)

// rule_set, rules, rule_explain, reset and rule_remove: the owner's live
// turn may change rules, a scheduled one may only read them.
func TestWidgetRules(t *testing.T) {
	_, widget, hub := newTools(t)
	ctx := ownerCtx()
	if _, err := hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{
		ID: "acme", Title: "Acme", Root: surface.Node{"type": "divider"}}}); err != nil {
		t.Fatal(err)
	}
	rule := map[string]interface{}{"id": "short", "match": []interface{}{map[string]interface{}{"id": "ac*"}},
		"set": map[string]interface{}{"max_height": 400, "span": 2}}
	ok, out := execTool(t, widget, ctx, map[string]interface{}{"action": "rule_set", "rule": rule})
	if !ok || !strings.Contains(out, "position 1") {
		t.Fatalf("rule_set = %v %s", ok, out)
	}
	if w, _ := hub.HomeWidget("acme"); w.MaxHeight != 400 || w.Span != 2 {
		t.Fatalf("tile = %+v", w)
	}
	ok, out = execTool(t, widget, ctx, map[string]interface{}{"action": "rule_set",
		"rule": `{"id":"bad","match":[{"id":"x"}],"set":{"span":9}}`})
	if ok || !strings.Contains(out, "span") {
		t.Fatalf("a bad rule = %v %s", ok, out)
	}
	ok, out = execTool(t, widget, cronCtx(), map[string]interface{}{"action": "rules"})
	if !ok || !strings.Contains(out, `"position":1`) || !strings.Contains(out, `"id":"short"`) {
		t.Fatalf("rules = %v %s", ok, out)
	}
	ok, out = execTool(t, widget, ctx, map[string]interface{}{"action": "rule_explain", "id": "acme"})
	if !ok || !strings.Contains(out, `"prop":"max_height","value":"400","source":"rule short"`) {
		t.Fatalf("rule_explain = %v %s", ok, out)
	}
	if ok, _ := execTool(t, widget, cronCtx(), map[string]interface{}{"action": "rule_remove", "id": "short"}); ok {
		t.Fatal("a scheduled turn removed a rule")
	}
	if ok, out := execTool(t, widget, ctx, map[string]interface{}{"action": "reset", "id": "acme"}); !ok || !strings.Contains(out, "nothing changed") {
		t.Fatalf("reset = %v %s", ok, out)
	}
	if ok, out := execTool(t, widget, ctx, map[string]interface{}{"action": "rule_remove", "id": "short"}); !ok {
		t.Fatalf("rule_remove = %s", out)
	}
	if w, _ := hub.HomeWidget("acme"); w.MaxHeight != 0 || w.Span != 2 {
		t.Fatalf("after removal = %+v", w)
	}
}

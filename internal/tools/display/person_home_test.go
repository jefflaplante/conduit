package display

import (
	"context"
	"strings"
	"testing"

	"conduit/internal/approval"
	"conduit/internal/principal"
)

func aliceCtx(t *testing.T, home bool) context.Context {
	t.Helper()
	p, err := principal.Member("m_alice")
	if err != nil {
		t.Fatal(err)
	}
	live := approval.WithInteractiveOrigin(sessionCtx(), approval.Origin{Source: "websocket"})
	return principal.WithHome(principal.With(live, p), home)
}

// The page and view actions of a member's turn work on their own home, and
// on nothing with home off.
func TestMemberPageAndViewActions(t *testing.T) {
	canvas, widget, hub := newTools(t)
	type args = map[string]interface{}
	do := func(ctx context.Context, tool string, a args) (bool, string) {
		if tool == "canvas" {
			return execTool(t, canvas, ctx, a)
		}
		return execTool(t, widget, ctx, a)
	}
	tile := args{"type": "metric", "id": "now", "label": "Now", "value": "1"}
	if ok, out := do(ownerCtx(), "widget", args{"action": "page_set", "name": "OWNERS"}); !ok {
		t.Fatal(out)
	}
	alice := aliceCtx(t, true)
	for _, s := range []struct {
		tool string
		args args
		ok   bool
		want string
	}{
		{"widget", args{"action": "page_set", "name": "Garden"}, true, "Garden"},
		{"widget", args{"action": "put", "slot": "home", "id": "w", "page": "2", "fields": []interface{}{"now"}, "root": tile}, true, "saved"},
		{"widget", args{"action": "patch", "slot": "home", "id": "w", "data": args{"now": args{"value": "7"}}}, true, "Fields: now"},
		{"widget", args{"action": "pages"}, true, `"name":"Garden","tiles":["w"]`},
		{"widget", args{"action": "list"}, true, `"home_pages"`},
		{"widget", args{"action": "save", "id": "w", "name": "water"}, true, "View water saved"},
		{"widget", args{"action": "save_page", "page": "Garden", "name": "garden"}, true, "saved (page)"},
		{"widget", args{"action": "show", "name": "water", "id": "w2", "page": "1"}, true, "on page 1"},
		{"widget", args{"action": "show", "name": "water", "refresh_every": "1h", "refresh_instructions": "x"}, true, "Refresh: 1h"},
		{"widget", args{"action": "place", "id": "w", "page": "1"}, true, "It is on page 1"},
		{"widget", args{"action": "show_page", "name": "garden"}, true, "shown on page Garden"},
		{"widget", args{"action": "reset", "page": "1"}, true, "The tiles of page 1"},
		{"widget", args{"action": "page_remove", "page": "OWNERS"}, false, "Garden"},
		{"widget", args{"action": "page_layout", "page": "1", "layout": args{"kind": "columns", "widths": []interface{}{0.5, 0.5}}}, true, "columns"},
		{"widget", args{"action": "pages"}, true, `"kind":"columns"`},
		{"widget", args{"action": "rule_set", "rule": args{"id": "small", "match": []interface{}{args{"id": "w"}}, "set": args{"max_height": 120}}}, true, "small"},
		{"widget", args{"action": "rules"}, true, "small"},
		{"widget", args{"action": "rule_explain", "id": "w"}, true, "rule small"},
		{"widget", args{"action": "rule_remove", "id": "small"}, true, "removed"},
		{"canvas", args{"action": "set", "root": tile}, true, ""},
		{"canvas", args{"action": "save", "name": "now"}, true, "saved (canvas)"},
		{"canvas", args{"action": "views"}, true, "3 saved views"},
		{"canvas", args{"action": "forget", "name": "now"}, true, "forgotten"},
	} {
		ok, out := do(alice, s.tool, s.args)
		if ok != s.ok || !strings.Contains(out, s.want) || strings.Contains(out, "OWNERS") && s.args["action"] != "page_remove" {
			t.Fatalf("%s %v: ok=%v %s", s.tool, s.args, ok, out)
		}
		if ok, _ := do(aliceCtx(t, false), s.tool, s.args); ok && s.args["action"] != "list" && s.args["action"] != "set" {
			t.Fatalf("%v was allowed with home off", s.args)
		}
	}
	if pages, _ := hub.HomePages(); len(pages) != 2 || pages[1].Name != "OWNERS" {
		t.Fatal("the owner's pages changed", pages)
	}
	if views, _ := hub.Views(); len(views) != 0 {
		t.Fatal("a member's view is among the owner's")
	}
}

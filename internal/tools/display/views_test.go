package display

import (
	"context"
	"strings"
	"testing"

	"conduit/internal/approval"
	"conduit/internal/principal"
	"conduit/internal/tools/types"
)

func execTool(t *testing.T, tool types.Tool, ctx context.Context, args map[string]interface{}) (bool, string) {
	t.Helper()
	res, err := tool.Execute(ctx, args)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Success {
		return false, res.Error
	}
	return true, res.Content
}

func energyRoot() map[string]interface{} {
	return map[string]interface{}{"type": "stack", "children": []interface{}{
		map[string]interface{}{"type": "metric", "id": "power", "label": "Power", "value": "1"},
		map[string]interface{}{"type": "gauge", "id": "flow", "label": "Flow", "value": float64(3)},
	}}
}

func TestCanvasViews(t *testing.T) {
	canvas, _, hub := newTools(t)
	ctx := ownerCtx()
	steps := []struct {
		name string
		args map[string]interface{}
		ok   bool
		want []string
		not  []string
	}{
		{"set", map[string]interface{}{"action": "set", "title": "Energy", "root": energyRoot()}, true, nil, nil},
		{"save named fields", map[string]interface{}{"action": "save", "name": "energy", "description": "Power and flow",
			"fields": []interface{}{map[string]interface{}{"id": "power", "note": "kW now"}, "flow"}}, true,
			[]string{"View energy saved (canvas)", "power (metric: kW now), flow (gauge)"}, nil},
		{"save unknown field", map[string]interface{}{"action": "save", "name": "other", "fields": []interface{}{"nope"}}, false,
			[]string{"node ids present: power, flow"}, nil},
		{"show with data", map[string]interface{}{"action": "show", "name": "energy", "data": map[string]interface{}{"power": map[string]interface{}{"value": "2"}}}, true,
			[]string{"View energy on the canvas", "Fields: power"}, []string{`"type"`, "Power and flow"}},
		{"data as JSON text", map[string]interface{}{"action": "show", "name": "energy", "data": `{"flow": {"value": 4}}`}, true, nil, nil},
		{"unknown field", map[string]interface{}{"action": "show", "name": "energy", "data": map[string]interface{}{"temp": map[string]interface{}{"value": "1"}}}, false,
			[]string{"fields are: power, flow"}, nil},
		{"unknown view", map[string]interface{}{"action": "show", "name": "ghost"}, false, []string{"canvas views: energy"}, nil},
		{"views", map[string]interface{}{"action": "views"}, true,
			[]string{"1 saved views", "- energy (canvas): Power and flow. Fields: power (metric: kW now), flow (gauge)."}, nil},
		{"forget", map[string]interface{}{"action": "forget", "name": "energy"}, true, []string{"View energy (canvas) forgotten"}, nil},
		{"views empty", map[string]interface{}{"action": "views"}, true, []string{"No saved views."}, nil},
	}
	for _, s := range steps {
		ok, out := execTool(t, canvas, ctx, s.args)
		if ok != s.ok {
			t.Fatalf("%s: ok = %v: %s", s.name, ok, out)
		}
		for _, w := range s.want {
			if !strings.Contains(out, w) {
				t.Fatalf("%s: %q lacks %q", s.name, out, w)
			}
		}
		for _, w := range s.not {
			if strings.Contains(out, w) {
				t.Fatalf("%s: %q has %q", s.name, out, w)
			}
		}
	}
	shown := hub.Store().Snapshot("sess-1").Canvas
	if shown.Title != "Energy" {
		t.Fatalf("canvas = %+v", shown)
	}
}

// Views are the owner's: a turn that is neither a live owner turn nor a
// scheduled job is refused every view action.
func TestCanvasViewsNeedTheOwner(t *testing.T) {
	canvas, _, _ := newTools(t)
	execTool(t, canvas, ownerCtx(), map[string]interface{}{"action": "set", "root": energyRoot()})
	if ok, out := execTool(t, canvas, ownerCtx(), map[string]interface{}{"action": "save", "name": "energy"}); !ok {
		t.Fatal(out)
	}
	cron := principal.With(approval.WithNonInteractive(sessionCtx(), "cron"), principal.Owner)
	for _, tc := range []struct {
		ctx    context.Context
		action string
		ok     bool
	}{
		{sessionCtx(), "views", false},
		{approval.WithNonInteractive(sessionCtx(), "automation"), "show", false},
		{approval.WithNonInteractive(sessionCtx(), "view_refresh"), "show", false},
		{approval.WithNonInteractive(sessionCtx(), "wake:x"), "save", false},
		{cron, "show", true},
		{cron, "views", true},
	} {
		ok, out := execTool(t, canvas, tc.ctx, map[string]interface{}{"action": tc.action, "name": "energy"})
		if ok != tc.ok {
			t.Fatalf("%s: ok = %v: %s", tc.action, ok, out)
		}
	}
}

func TestWidgetViewsAndFields(t *testing.T) {
	_, widget, hub := newTools(t)
	ctx := ownerCtx()
	tile := map[string]interface{}{"type": "stack", "children": []interface{}{
		map[string]interface{}{"type": "metric", "id": "now", "label": "Now", "value": "1"},
	}}
	steps := []struct {
		name string
		args map[string]interface{}
		ok   bool
		want string
	}{
		{"fields on a dock widget", map[string]interface{}{"action": "put", "id": "d", "fields": []interface{}{"now"}, "root": tile}, false, "only to home tiles"},
		{"put with fields", map[string]interface{}{"action": "put", "slot": "home", "id": "water", "title": "Water", "fields": []interface{}{map[string]interface{}{"id": "now", "note": "litres"}}, "root": tile}, true, "Home tile water saved"},
		{"put unknown field", map[string]interface{}{"action": "put", "slot": "home", "id": "water", "fields": "nope", "root": tile}, false, "node ids present: now"},
		{"patch data", map[string]interface{}{"action": "patch", "slot": "home", "id": "water", "data": map[string]interface{}{"now": map[string]interface{}{"value": "5"}}}, true, "Fields: now (metric: litres)"},
		{"patch data on a session slot", map[string]interface{}{"action": "patch", "id": "water", "data": map[string]interface{}{"now": map[string]interface{}{}}}, false, "only to home tiles"},
		{"patch data on a dock slot", map[string]interface{}{"action": "patch", "slot": "dock", "id": "water", "data": map[string]interface{}{"now": map[string]interface{}{}}}, false, "only to home tiles"},
		{"patch data and node", map[string]interface{}{"action": "patch", "slot": "home", "id": "water", "node_id": "now", "data": map[string]interface{}{}}, false, "not both"},
		{"patch unknown field", map[string]interface{}{"action": "patch", "slot": "home", "id": "water", "data": map[string]interface{}{"x": map[string]interface{}{}}}, false, "fields are: now"},
		{"save", map[string]interface{}{"action": "save", "id": "water", "name": "water", "description": "Water now"}, true, "View water saved (tile). Fields: now (metric: litres)"},
		{"page", map[string]interface{}{"action": "page_set", "name": "Energy"}, true, "added"},
		{"show elsewhere", map[string]interface{}{"action": "show", "name": "water", "id": "water-2", "page": "Energy", "data": map[string]interface{}{"now": map[string]interface{}{"value": "8"}}}, true, "No refresh schedule."},
		{"show with a schedule", map[string]interface{}{"action": "show", "name": "water", "id": "water-3", "refresh_every": "2h", "refresh_instructions": "read the meter"}, true, "Refresh: 2h."},
		{"forget the copy", map[string]interface{}{"action": "remove", "slot": "home", "id": "water-3"}, true, "removed"},
		{"save page", map[string]interface{}{"action": "save_page", "page": "2", "name": "energy"}, true, "View energy saved (page). Fields: water-2/now (metric: litres)"},
		{"show page", map[string]interface{}{"action": "show_page", "name": "energy", "page": "1"}, true, "View energy shown on page Home (1 tiles)"},
		{"show page unknown field", map[string]interface{}{"action": "show_page", "name": "energy", "data": map[string]interface{}{"now": map[string]interface{}{}}}, false, "fields are: water-2/now"},
	}
	for _, s := range steps {
		ok, out := execTool(t, widget, ctx, s.args)
		if ok != s.ok || !strings.Contains(out, s.want) {
			t.Fatalf("%s: ok = %v, %q lacks %q", s.name, ok, out, s.want)
		}
	}
	if _, ok := hub.HomeWidget("water"); ok {
		t.Fatal("show_page onto page 1 kept a tile of that page the view does not hold")
	}
	if w, _ := hub.HomeWidget("water-2"); w.Page != "main" {
		t.Fatalf("water-2 page = %q (show_page onto page 1 moves it there)", w.Page)
	}
	if ok, out := execTool(t, widget, ctx, map[string]interface{}{"action": "list"}); !ok || !strings.Contains(out, `"fields":[{"id":"now","type":"metric","note":"litres"}]`) {
		t.Fatalf("list does not show fields: %s", out)
	}
	if ok, _ := execTool(t, widget, approval.WithNonInteractive(sessionCtx(), "view_refresh"), map[string]interface{}{"action": "show", "name": "water"}); ok {
		t.Fatal("a view refresh turn changed the home screen")
	}
}

// Views need the owner principal: a live turn with no principal, or one
// acting for a member, is refused every view action, on both tools.
func TestViewActionsNeedTheOwnerPrincipal(t *testing.T) {
	canvas, widget, hub := newTools(t)
	execTool(t, canvas, ownerCtx(), map[string]interface{}{"action": "set", "root": energyRoot()})
	if ok, out := execTool(t, canvas, ownerCtx(), map[string]interface{}{"action": "save", "name": "energy"}); !ok {
		t.Fatal(out)
	}
	member, err := principal.Member("m_rex")
	if err != nil {
		t.Fatal(err)
	}
	live := approval.WithInteractiveOrigin(sessionCtx(), approval.Origin{Source: "test"})
	for name, ctx := range map[string]context.Context{
		"live, no principal": live,
		"live member":        principal.With(live, member),
		"cron as a member":   principal.With(approval.WithNonInteractive(sessionCtx(), "cron"), member),
	} {
		for _, args := range []map[string]interface{}{
			{"action": "views"},
			{"action": "show", "name": "energy"},
			{"action": "save", "name": "other"},
			{"action": "forget", "name": "energy"},
		} {
			if ok, _ := execTool(t, canvas, ctx, args); ok {
				t.Errorf("%s: Canvas %s was allowed", name, args["action"])
			}
		}
		for _, args := range []map[string]interface{}{
			{"action": "save", "id": "x", "name": "x"},
			{"action": "show", "name": "energy"},
			{"action": "save_page", "page": "1", "name": "p"},
			{"action": "show_page", "name": "energy"},
			{"action": "patch", "slot": "home", "id": "x", "data": map[string]interface{}{"v": map[string]interface{}{}}},
		} {
			if ok, _ := execTool(t, widget, ctx, args); ok {
				t.Errorf("%s: Widget %s was allowed", name, args["action"])
			}
		}
	}
	if list, _ := hub.ViewSummaries(); len(list) != 1 || list[0].Name != "energy" {
		t.Fatalf("views after refused calls = %v", list)
	}
}

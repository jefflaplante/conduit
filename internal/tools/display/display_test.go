package display

import (
	"context"
	"strings"
	"testing"

	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

func newTools(t *testing.T) (types.Tool, types.Tool, *surface.Hub) {
	t.Helper()
	hub := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	svc := &types.ToolServices{Surface: hub}
	return NewCanvasTool(svc), NewWidgetTool(svc), hub
}

func sessionCtx() context.Context {
	return types.WithRequestContext(context.Background(), "tui_user", "user", "sess-1")
}

func TestToolsAreNilWithoutSurface(t *testing.T) {
	if NewCanvasTool(&types.ToolServices{}) != nil || NewWidgetTool(nil) != nil {
		t.Fatal("tools must be nil when the surface service is off")
	}
}

func TestCanvasSetPatchGetClear(t *testing.T) {
	canvas, _, hub := newTools(t)
	delivered := 0
	hub.SetDeliverer(func(key string, op *surface.Op) int {
		if key != "sess-1" {
			t.Errorf("delivered to %q", key)
		}
		delivered++
		return 1
	})
	ctx := sessionCtx()

	res, err := canvas.Execute(ctx, map[string]interface{}{
		"action": "set", "title": "T",
		"root": map[string]interface{}{"type": "gauge", "id": "g", "value": float64(5)},
	})
	if err != nil || !res.Success {
		t.Fatalf("set: %v %+v", err, res)
	}
	if !strings.Contains(res.Content, "Shown on 1 client") {
		t.Errorf("content = %q", res.Content)
	}

	// Nodes sent as JSON text are accepted too.
	res, _ = canvas.Execute(ctx, map[string]interface{}{
		"action": "patch", "node_id": "g", "node": `{"type":"gauge","value":9}`,
	})
	if !res.Success {
		t.Fatalf("patch: %+v", res)
	}

	res, _ = canvas.Execute(ctx, map[string]interface{}{"action": "get"})
	if !res.Success || !strings.Contains(res.Content, `"value":9`) || !strings.Contains(res.Content, `"rev":2`) {
		t.Fatalf("get = %q", res.Content)
	}

	res, _ = canvas.Execute(ctx, map[string]interface{}{"action": "clear"})
	if !res.Success || delivered != 3 {
		t.Fatalf("clear: %+v delivered=%d", res, delivered)
	}
}

func TestCanvasErrorsAreActionable(t *testing.T) {
	canvas, _, _ := newTools(t)
	ctx := sessionCtx()

	res, _ := canvas.Execute(ctx, map[string]interface{}{"action": "set", "root": map[string]interface{}{"type": "iframe"}})
	if res.Success || !strings.Contains(res.Error, "unknown node type") {
		t.Fatalf("invalid scene: %+v", res)
	}
	res, _ = canvas.Execute(ctx, map[string]interface{}{"action": "set"})
	if res.Success || !strings.Contains(res.Error, "root is required") {
		t.Fatalf("missing root: %+v", res)
	}
	res, _ = canvas.Execute(ctx, map[string]interface{}{"action": "explode"})
	if res.Success || res.ErrorDetails == nil || len(res.ErrorDetails.AvailableValues) != 4 {
		t.Fatalf("bad action: %+v", res)
	}
	res, _ = canvas.Execute(ctx, map[string]interface{}{"action": "set", "root": "not json"})
	if res.Success || !strings.Contains(res.Error, "not a JSON object") {
		t.Fatalf("bad JSON text: %+v", res)
	}
	res, _ = canvas.Execute(context.Background(), map[string]interface{}{"action": "clear"})
	if res.Success || !strings.Contains(res.Error, "not bound to a session") {
		t.Fatalf("no session: %+v", res)
	}
}

func TestCanvasWithoutClientSaysSo(t *testing.T) {
	canvas, _, _ := newTools(t)
	res, _ := canvas.Execute(sessionCtx(), map[string]interface{}{
		"action": "set", "root": map[string]interface{}{"type": "divider"},
	})
	if !res.Success || !strings.Contains(res.Content, "No surface-capable client") {
		t.Fatalf("content = %q", res.Content)
	}
}

func TestWidgetLifecycle(t *testing.T) {
	_, widget, _ := newTools(t)
	ctx := sessionCtx()
	root := map[string]interface{}{"type": "progress", "id": "p", "value": 0.5}

	if res, _ := widget.Execute(ctx, map[string]interface{}{"action": "put", "id": "w1", "title": "Deploy", "slot": "dock", "root": root}); !res.Success {
		t.Fatalf("put: %+v", res)
	}
	if res, _ := widget.Execute(ctx, map[string]interface{}{"action": "put", "root": root}); res.Success {
		t.Fatal("put without id accepted")
	}
	if res, _ := widget.Execute(ctx, map[string]interface{}{"action": "patch", "id": "w1", "node_id": "p", "node": map[string]interface{}{"type": "progress", "value": float64(1)}}); !res.Success {
		t.Fatalf("patch: %+v", res)
	}
	res, _ := widget.Execute(ctx, map[string]interface{}{"action": "list"})
	if !res.Success || !strings.Contains(res.Content, `"id":"w1"`) || !strings.Contains(res.Content, `"value":1`) {
		t.Fatalf("list = %q", res.Content)
	}
	if res, _ := widget.Execute(ctx, map[string]interface{}{"action": "remove", "id": "nope"}); res.Success {
		t.Fatal("removing unknown widget succeeded")
	}
	if res, _ := widget.Execute(ctx, map[string]interface{}{"action": "remove", "id": "w1"}); !res.Success {
		t.Fatalf("remove: %+v", res)
	}
	res, _ = widget.Execute(ctx, map[string]interface{}{"action": "list"})
	if !strings.Contains(res.Content, `"widgets":[]`) {
		t.Fatalf("list after remove = %q", res.Content)
	}
}

func TestDescriptionsCarrySchema(t *testing.T) {
	canvas, widget, _ := newTools(t)
	if !strings.Contains(canvas.Description(), "- status_list") {
		t.Error("Canvas description is missing the node vocabulary")
	}
	if canvas.Name() != "Canvas" || widget.Name() != "Widget" {
		t.Error("unexpected tool names")
	}
	if st := canvas.(*CanvasTool).SelfTest(context.Background(), nil); st.Status != types.SelfTestStatusOK {
		t.Errorf("selftest = %+v", st)
	}
}

func TestCanvasTemplatesAndFreeLayout(t *testing.T) {
	canvas, _, hub := newTools(t)
	ctx := sessionCtx()

	res, _ := canvas.Execute(ctx, map[string]interface{}{"action": "templates"})
	if !res.Success || !strings.Contains(res.Content, `"templates":[]`) {
		t.Fatalf("templates with no client = %q", res.Content)
	}

	hub.SetTemplateLister(func(key string) []surface.Template {
		if key != "sess-1" {
			return nil
		}
		return []surface.Template{{Name: "incident", Slots: []surface.TemplateSlot{{Name: "headline"}}}}
	})
	res, _ = canvas.Execute(ctx, map[string]interface{}{"action": "templates"})
	if !res.Success || !strings.Contains(res.Content, `"name":"incident"`) || !strings.Contains(res.Content, "optional") {
		t.Fatalf("templates = %q", res.Content)
	}

	// A template the client never offered is still accepted: the client
	// falls back to stacking the children.
	res, _ = canvas.Execute(ctx, map[string]interface{}{
		"action": "set",
		"root":   `{"type":"template","name":"unknown-layout","children":[{"type":"text","value":"x","slot":"a"}]}`,
	})
	if !res.Success {
		t.Fatalf("template set: %+v", res)
	}

	// Every usage example must validate, including the free-layout one.
	for _, ex := range canvas.(*CanvasTool).GetUsageExamples() {
		if ex.Args["action"] != "set" {
			continue
		}
		if r, _ := canvas.Execute(ctx, ex.Args); !r.Success {
			t.Errorf("example %q rejected: %+v", ex.Name, r)
		}
	}
	if !strings.Contains(canvas.Description(), "span=") || !strings.Contains(canvas.Description(), "- template") {
		t.Error("Canvas description is missing the layout properties or the template node")
	}
}

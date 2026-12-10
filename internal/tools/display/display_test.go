package display

import (
	"context"
	"errors"
	"strings"
	"testing"

	"conduit/internal/approval"
	"conduit/internal/principal"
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
	if res.Success || res.ErrorDetails == nil || len(res.ErrorDetails.AvailableValues) != 10 {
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

func ownerCtx() context.Context {
	return principal.With(approval.WithInteractiveOrigin(sessionCtx(), approval.Origin{Source: "test"}), principal.Owner)
}

type memHome struct{ saved []*surface.Widget }

func (m *memHome) LoadHome() ([]*surface.Widget, error) { return m.saved, nil }
func (m *memHome) SaveHome(w []*surface.Widget) error   { m.saved = w; return nil }

type refreshLog struct{ set, cleared []string }

func (r *refreshLog) SetRefresh(w *surface.Widget, cron string) error {
	r.set = append(r.set, w.ID+" "+cron)
	return nil
}
func (r *refreshLog) ClearRefresh(id string) error { r.cleared = append(r.cleared, id); return nil }

func TestHomeTiles(t *testing.T) {
	_, widget, hub := newTools(t)
	store := &memHome{}
	jobs := &refreshLog{}
	hub.SetHomePersister(store)
	hub.SetRefreshScheduler(jobs)
	ctx := ownerCtx()

	res, _ := widget.Execute(ctx, map[string]interface{}{
		"action": "put", "id": "weather", "slot": "home", "order": float64(2), "title": "Weather",
		"refresh_every": "30m", "refresh_instructions": "Forecast for the user's town",
		"root": map[string]interface{}{"type": "metric", "id": "now", "label": "Now", "value": "12", "unit": "C"},
	})
	if !res.Success || !strings.Contains(res.Content, "Refresh: 30m") {
		t.Fatalf("home put: %+v", res)
	}
	if len(jobs.set) != 1 || len(store.saved) != 1 {
		t.Fatalf("jobs=%v saved=%d", jobs.set, len(store.saved))
	}
	// Home tiles are not this conversation's widgets.
	if n := len(hub.Store().Snapshot("sess-1").Widgets); n != 0 {
		t.Fatalf("home tile stored on the session (%d widgets)", n)
	}

	// A tile's width: set with span, kept by a put that omits it, refused
	// out of range and on widgets that are not home tiles.
	scene := map[string]interface{}{"type": "metric", "label": "Now", "value": "12"}
	res, _ = widget.Execute(ctx, map[string]interface{}{"action": "put", "id": "markets", "slot": "home", "span": float64(2), "root": scene})
	if !res.Success {
		t.Fatalf("put with span: %+v", res)
	}
	res, _ = widget.Execute(ctx, map[string]interface{}{"action": "put", "id": "markets", "slot": "home", "root": scene})
	if w, ok := hub.HomeWidget("markets"); !res.Success || !ok || w.Span != 2 {
		t.Fatalf("span not kept: %+v %+v", res, w)
	}
	res, _ = widget.Execute(ctx, map[string]interface{}{"action": "put", "id": "markets", "slot": "home", "span": float64(9), "root": scene})
	if res.Success || !strings.Contains(res.Error, "1 to 4") {
		t.Fatalf("span 9: %+v", res)
	}
	res, _ = widget.Execute(ctx, map[string]interface{}{"action": "put", "id": "dock-one", "span": float64(2), "root": scene})
	if res.Success || !strings.Contains(res.Error, "home tiles") {
		t.Fatalf("span on a dock widget: %+v", res)
	}
	if _, err := hub.ApplyHome(&surface.Op{Op: surface.OpWidgetRemove, WidgetID: "markets"}); err != nil {
		t.Fatal(err)
	}

	// Hiding a built-in tile needs no scene.
	res, _ = widget.Execute(ctx, map[string]interface{}{"action": "put", "id": "news", "slot": "home", "hidden": true})
	if !res.Success || !strings.Contains(res.Content, "hidden") {
		t.Fatalf("hide: %+v", res)
	}

	// Patch and remove find a home tile by id without being told the slot.
	res, _ = widget.Execute(ctx, map[string]interface{}{
		"action": "patch", "id": "weather", "node_id": "now",
		"node": map[string]interface{}{"type": "metric", "label": "Now", "value": "9", "unit": "C"},
	})
	if !res.Success || !strings.Contains(res.Content, "Home tile weather updated") {
		t.Fatalf("home patch: %+v", res)
	}

	res, _ = widget.Execute(ctx, map[string]interface{}{"action": "list"})
	if !res.Success || !strings.Contains(res.Content, `"home":[`) || !strings.Contains(res.Content, `"every":"30m"`) || !strings.Contains(res.Content, `"value":"9"`) {
		t.Fatalf("list = %q", res.Content)
	}

	// Clearing the conversation's widgets leaves the home screen alone.
	res, _ = widget.Execute(ctx, map[string]interface{}{"action": "clear"})
	if snap, _ := hub.HomeSnapshot(); !res.Success || len(snap.Widgets) != 2 {
		t.Fatalf("clear touched the home screen: %+v", res)
	}

	res, _ = widget.Execute(ctx, map[string]interface{}{"action": "remove", "id": "weather"})
	if !res.Success || len(jobs.cleared) != 1 || jobs.cleared[0] != "weather" {
		t.Fatalf("home remove: %+v cleared=%v", res, jobs.cleared)
	}

	res, _ = widget.Execute(ctx, map[string]interface{}{
		"action": "put", "id": "x", "slot": "home", "order": float64(5000),
		"root": map[string]interface{}{"type": "divider"},
	})
	if res.Success {
		t.Error("out-of-range order was accepted")
	}
	res, _ = widget.Execute(ctx, map[string]interface{}{
		"action": "put", "id": "dock-thing", "refresh_every": "1h", "refresh_instructions": "x",
		"root": map[string]interface{}{"type": "divider"},
	})
	if res.Success {
		t.Error("refresh was accepted on a widget that is not a home tile")
	}
	if !strings.Contains(widget.Description(), "home screen") || !strings.Contains(widget.Description(), "refresh_every") {
		t.Error("Widget description does not explain home tiles and refresh")
	}
}

func TestHomeWritesNeedTheOwnerOrAScheduledJob(t *testing.T) {
	_, widget, hub := newTools(t)
	put := map[string]interface{}{
		"action": "put", "id": "weather", "slot": "home",
		"root": map[string]interface{}{"type": "divider"},
	}
	for name, ctx := range map[string]context.Context{
		"unknown origin":   sessionCtx(),
		"automation token": approval.WithNonInteractive(sessionCtx(), "websocket_automation"),
	} {
		if res, _ := widget.Execute(ctx, put); res.Success {
			t.Errorf("%s changed the home screen", name)
		}
	}
	if snap, _ := hub.HomeSnapshot(); len(snap.Widgets) != 0 {
		t.Fatal("a refused write reached the home screen")
	}
	for name, ctx := range map[string]context.Context{
		"owner":     ownerCtx(),
		"cron":      principal.With(approval.WithNonInteractive(sessionCtx(), "cron"), principal.Owner),
		"heartbeat": principal.With(approval.WithNonInteractive(sessionCtx(), "heartbeat"), principal.Owner),
	} {
		if res, _ := widget.Execute(ctx, put); !res.Success {
			t.Errorf("%s was refused: %+v", name, res)
		}
	}
	// A conversation's own widgets need no such origin.
	res, _ := widget.Execute(sessionCtx(), map[string]interface{}{
		"action": "put", "id": "mine", "root": map[string]interface{}{"type": "divider"},
	})
	if !res.Success {
		t.Errorf("session widget refused: %+v", res)
	}
}

type stubImages struct{}

func (stubImages) ImportPath(_ context.Context, path string) (*surface.ImageRef, error) {
	if path != "charts/ok.png" {
		return nil, errors.New("no file at \"" + path + "\"")
	}
	return &surface.ImageRef{ID: "0123456789abcdef0123456789abcdef", MediaType: "image/png", Width: 8, Height: 4}, nil
}

func (stubImages) ImportURL(context.Context, string) (*surface.ImageRef, error) {
	return nil, errors.New("offline")
}

func (stubImages) Lookup(string) (*surface.ImageRef, bool) { return nil, false }

func TestCanvasShowsImages(t *testing.T) {
	canvas, widget, hub := newTools(t)
	hub.SetDeliverer(func(string, *surface.Op) int { return 1 })
	ctx := sessionCtx()
	scene := func(path string) map[string]interface{} {
		return map[string]interface{}{"type": "stack", "children": []interface{}{
			map[string]interface{}{"type": "image", "id": "pic", "path": path, "alt": "A chart"},
		}}
	}

	// No media store: the tool says so instead of drawing a broken image.
	res, _ := canvas.Execute(ctx, map[string]interface{}{"action": "set", "root": scene("charts/ok.png")})
	if res.Success || !strings.Contains(res.Error, "media store") {
		t.Fatalf("without a store: %+v", res)
	}

	hub.SetImageImporter(stubImages{})
	res, _ = canvas.Execute(ctx, map[string]interface{}{"action": "set", "root": scene("charts/ok.png")})
	if !res.Success {
		t.Fatalf("set with an image: %+v", res)
	}
	res, _ = canvas.Execute(ctx, map[string]interface{}{"action": "get"})
	if !strings.Contains(res.Content, `"media":"0123456789abcdef0123456789abcdef"`) || !strings.Contains(res.Content, `"w":8`) {
		t.Fatalf("get = %s", res.Content)
	}

	// A file that is not there fails the call and names the node.
	res, _ = canvas.Execute(ctx, map[string]interface{}{"action": "set", "root": scene("charts/missing.png")})
	if res.Success || !strings.Contains(res.Error, "image pic") {
		t.Fatalf("missing file: %+v", res)
	}
	res, _ = canvas.Execute(ctx, map[string]interface{}{
		"action": "patch", "node_id": "pic",
		"node": map[string]interface{}{"type": "image", "id": "pic", "url": "https://example.com/a.png"},
	})
	if res.Success {
		t.Fatalf("a failed fetch was accepted: %+v", res)
	}
	// Widgets take images the same way.
	res, _ = widget.Execute(ctx, map[string]interface{}{"action": "put", "id": "badge", "root": scene("charts/ok.png")})
	if !res.Success {
		t.Fatalf("widget with an image: %+v", res)
	}
	if !strings.Contains(canvas.Description(), "image") {
		t.Error("the Canvas description does not mention images")
	}
}

// The tool description carries only the index of node types; properties
// and guides come from the describe action, which needs no session.
func TestDescribeDisclosesNodesOnDemand(t *testing.T) {
	canvas, widget, _ := newTools(t)
	desc := canvas.Description()
	if strings.Contains(desc, "value*=") || strings.Contains(desc, "A weather tile that reads well") {
		t.Error("Canvas description still carries node properties or a guide")
	}
	if len(desc) > 5000 {
		t.Errorf("Canvas description is %d characters; the index should stay small", len(desc))
	}
	if !strings.Contains(desc, "- forecast") || !strings.Contains(desc, "action=describe") {
		t.Error("Canvas description does not index the node types or name describe")
	}
	ctx := context.Background()
	for _, tool := range []types.Tool{canvas, widget} {
		res, err := tool.Execute(ctx, map[string]interface{}{
			"action": "describe", "nodes": []interface{}{"metric", "forecast", "nope"}, "guide": "weather",
		})
		if err != nil || !res.Success {
			t.Fatalf("%s describe: %+v %v", tool.Name(), res, err)
		}
		for _, want := range []string{"- metric: ", "- forecast: ", "days", "Guide weather: ", "Not node types: nope"} {
			if !strings.Contains(res.Content, want) {
				t.Errorf("%s describe is missing %q", tool.Name(), want)
			}
		}
		if strings.Contains(res.Content, "- html") {
			t.Errorf("%s describe returned nodes that were not asked for", tool.Name())
		}
	}
	res, _ := canvas.Execute(ctx, map[string]interface{}{"action": "describe", "nodes": "kv, table"})
	if !strings.Contains(res.Content, "- kv: ") || !strings.Contains(res.Content, "- table: ") {
		t.Errorf("describe does not take a comma separated list: %q", res.Content)
	}
	res, _ = canvas.Execute(ctx, map[string]interface{}{"action": "describe"})
	if !strings.Contains(res.Content, "- html: ") || !strings.Contains(res.Content, "Guide links: ") {
		t.Error("describe with nothing named does not return the whole vocabulary")
	}
}

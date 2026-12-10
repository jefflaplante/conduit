package gateway

import (
	"strings"
	"testing"

	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// newViewsHarness is the pages harness with saved views stored in the same
// gateway DB and the list delivered to the clients registered on it.
func newViewsHarness(t *testing.T) *pagesHarness {
	t.Helper()
	ph := newPagesHarness(t)
	ph.hub.SetViewPersister(viewStore{db: ph.store.db})
	ph.hub.SetViewsNotifier(ph.gw.deliverViews)
	return ph
}

func energyCanvas() surface.Node {
	return surface.Node{"type": "stack", "children": []interface{}{
		surface.Node{"type": "metric", "id": "power", "label": "Power", "value": "1"},
	}}
}

func noViewFrame(t *testing.T, c *Client, what string) {
	t.Helper()
	select {
	case data := <-c.Send:
		t.Fatalf("%s: %s was sent %s", what, c.ID, data)
	default:
	}
}

// A client without surface.views.v1 is sent nothing new: no surface_views
// when views change, and home frames byte-identical whether a tile has
// fields or not. A client with it is told the list when it changes, not
// when a show only changes data.
func TestViewsCapabilityGating(t *testing.T) {
	ph := newViewsHarness(t)
	legacy := ph.connect("legacy", false)
	paged := ph.connect("paged", true)
	viewer := ph.connect("viewer", true)
	viewer.setViewsCapable(true)

	if _, err := ph.hub.Apply("s1", &surface.Op{Op: surface.OpCanvasSet, Canvas: &surface.Canvas{Root: energyCanvas()}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ph.hub.SaveCanvasView("s1", surface.ViewInput{Name: "energy", Description: "Power now"}); err != nil {
		t.Fatal(err)
	}
	m := drainClientMessage(t, viewer)
	if m["type"] != "surface_views" {
		t.Fatalf("viewer got %v", m)
	}
	list := m["views"].([]interface{})
	if len(list) != 1 || list[0].(map[string]interface{})["name"] != "energy" || list[0].(map[string]interface{})["kind"] != "canvas" ||
		list[0].(map[string]interface{})["description"] != "Power now" {
		t.Fatalf("list = %v", list)
	}
	noViewFrame(t, legacy, "save")
	noViewFrame(t, paged, "save")

	// A data-only show changes no list.
	if _, _, err := ph.hub.ShowCanvasView(ph.gw.lifecycleCtx(), "s1", "energy",
		map[string]interface{}{"power": map[string]interface{}{"value": "2"}}); err != nil {
		t.Fatal(err)
	}
	noViewFrame(t, viewer, "data-only show")

	// The same tile put with and without fields: the legacy frame is the
	// same bytes apart from its rev, id and timestamp.
	root := surface.Node{"type": "metric", "id": "now", "label": "Now", "value": "12"}
	frames := make([]string, 0, 2)
	for _, fields := range [][]surface.Field{nil, {{ID: "now", Note: "litres"}}} {
		if _, err := ph.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "water", Title: "Water", Root: root, Fields: fields}}); err != nil {
			t.Fatal(err)
		}
		got := rawFrame(t, legacy)
		w, _ := ph.hub.HomeWidget("water")
		rev := "1"
		if len(frames) == 1 {
			rev = "2"
		}
		want := legacyFrame(t, got, `"op":"widget.put","rev":`+rev+`,"widget":{"id":"water","title":"Water","slot":"home","updated_at":"`+w.UpdatedAt+`","root":{"id":"now","label":"Now","type":"metric","value":"12"}}`)
		if string(got) != want {
			t.Fatalf("legacy frame:\n got %s\nwant %s", got, want)
		}
		frames = append(frames, string(got))
		drainClientMessage(t, paged)
		drainClientMessage(t, viewer)
	}
	if strings.Contains(frames[1], "fields") || strings.Contains(frames[1], "litres") {
		t.Fatalf("fields reached a client: %s", frames[1])
	}

	if _, err := ph.hub.ForgetView("energy"); err != nil {
		t.Fatal(err)
	}
	if m := drainClientMessage(t, viewer); m["type"] != "surface_views" || len(m["views"].([]interface{})) != 0 {
		t.Fatalf("after forget viewer got %v", m)
	}
	noViewFrame(t, legacy, "forget")
	noViewFrame(t, paged, "forget")
}

// client_hello: the views capability counts only on an owner surface
// connection, and such a client is sent the list (an empty array, never
// null) right after the home snapshot.
func TestHelloDeclaresViews(t *testing.T) {
	ph := newViewsHarness(t)
	caps := []string{protocol.CapabilitySurfaceV1, protocol.CapabilitySurfaceHomeV1, protocol.CapabilitySurfaceViewsV1}
	for _, tc := range []struct {
		name  string
		owner bool
		caps  []string
		want  bool
	}{
		{"owner", true, caps, true},
		{"automation token", false, caps, false},
		{"no surface", true, []string{protocol.CapabilitySurfaceViewsV1}, false},
		{"not declared", true, caps[:2], false},
	} {
		c := newTestWSClient(tc.name)
		c.Owner = tc.owner
		c.Send = make(chan []byte, 64)
		ph.gw.handleClientHello(c, &protocol.ClientHello{Client: "aegis-test", Capabilities: tc.caps})
		if c.ViewsCapable() != tc.want {
			t.Fatalf("%s: views = %v", tc.name, c.ViewsCapable())
		}
		sawViews := false
		for len(c.Send) > 0 {
			data := <-c.Send
			if strings.Contains(string(data), `"type":"surface_views"`) {
				sawViews = true
				if !strings.Contains(string(data), `"views":[]`) {
					t.Fatalf("%s: %s", tc.name, data)
				}
			}
		}
		if sawViews != tc.want {
			t.Fatalf("%s: surface_views sent = %v", tc.name, sawViews)
		}
	}
}

// surface_view_show: owner view clients only, a known canvas view is set on
// the session's canvas with no turn, anything else is an error followed by
// the list.
func TestUserOpensCanvasView(t *testing.T) {
	ph := newViewsHarness(t)
	sess, err := ph.gw.sessions.GetOrCreateSession("user1", "ws_test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ph.hub.Apply("draft", &surface.Op{Op: surface.OpCanvasSet, Canvas: &surface.Canvas{Title: "Energy", Root: energyCanvas()}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ph.hub.SaveCanvasView("draft", surface.ViewInput{Name: "energy"}); err != nil {
		t.Fatal(err)
	}
	viewer := ph.connect("viewer", true)
	viewer.setViewsCapable(true)
	other := ph.connect("other", true)
	show := func(c *Client, name string) {
		ph.gw.handleSurfaceViewShow(c, &protocol.SurfaceViewShow{Name: name, SessionKey: sess.Key})
	}

	show(other, "energy")
	if m := drainClientMessage(t, other); m["type"] != "error_response" || m["code"] != "forbidden" {
		t.Fatalf("a client without the capability got %v", m)
	}
	show(viewer, "Not A Name")
	if m := drainClientMessage(t, viewer); m["type"] != "error_response" {
		t.Fatalf("malformed name: %v", m)
	}
	show(viewer, "ghost")
	if m := drainClientMessage(t, viewer); m["type"] != "error_response" {
		t.Fatalf("unknown view: %v", m)
	}
	if m := drainClientMessage(t, viewer); m["type"] != "surface_views" {
		t.Fatalf("unknown view not followed by the list: %v", m)
	}

	show(viewer, "energy")
	snap := ph.hub.Store().Snapshot(sess.Key)
	if snap.Canvas == nil || snap.Canvas.Title != "Energy" {
		t.Fatalf("canvas after show = %+v", snap.Canvas)
	}
	// Opening a view runs no turn: nothing reaches the transcript.
	if msgs, err := ph.gw.sessions.GetMessages(sess.Key, 10); err != nil || len(msgs) != 0 {
		t.Fatalf("messages after opening a view: %d, %v", len(msgs), err)
	}
}

// A tile with fields is refreshed by patching values only.
func TestHomeRefreshPromptWithFields(t *testing.T) {
	w := &surface.Widget{ID: "water", Title: "Water", Refresh: &surface.Refresh{Every: "1h", Instructions: "Read the meter."},
		Fields: []surface.Field{{ID: "now", Type: "metric"}}}
	p := homeRefreshPrompt(w)
	for _, want := range []string{`action "patch"`, "now (metric)", "do not call put"} {
		if !strings.Contains(p, want) {
			t.Fatalf("prompt lacks %q:\n%s", want, p)
		}
	}
	w.Fields = nil
	if p := homeRefreshPrompt(w); !strings.Contains(p, `action "put"`) {
		t.Fatalf("a tile without fields is refreshed with put:\n%s", p)
	}
}

// Views and tile fields survive a restart through the gateway DB.
func TestViewsSurviveRestart(t *testing.T) {
	ph := newViewsHarness(t)
	if _, err := ph.hub.Apply("s1", &surface.Op{Op: surface.OpCanvasSet, Canvas: &surface.Canvas{Root: energyCanvas()}}); err != nil {
		t.Fatal(err)
	}
	if _, warn, err := ph.hub.SaveCanvasView("s1", surface.ViewInput{Name: "energy", Fields: []surface.FieldSpec{{ID: "power", Note: "kW"}}}); err != nil || warn != "" {
		t.Fatalf("save: %v %q", err, warn)
	}
	if _, err := ph.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "water",
		Root: surface.Node{"type": "metric", "id": "now", "label": "Now", "value": "1"}, Fields: []surface.Field{{ID: "now"}}}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ph.hub.ShowCanvasView(ph.gw.lifecycleCtx(), "s1", "energy", map[string]interface{}{"power": map[string]interface{}{"value": "9"}}); err != nil {
		t.Fatal(err)
	}

	again := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	again.SetHomePersister(ph.store)
	again.SetViewPersister(viewStore{db: ph.store.db})
	v, ok := again.SavedView("energy")
	if !ok || surface.FieldList(v.Fields) != "power (metric: kW)" {
		t.Fatalf("view after restart = %+v", v)
	}
	if got := v.Canvas.Root["children"].([]interface{})[0].(map[string]interface{})["value"]; got != "9" {
		t.Fatalf("latest data after restart = %v", got)
	}
	if w, ok := again.HomeWidget("water"); !ok || surface.FieldList(w.Fields) != "now (metric)" {
		t.Fatalf("tile fields after restart = %+v", w)
	}
}

// A view stored by an earlier build with refresh_instructions still loads;
// the key is ignored, and a row that no longer validates is deleted.
func TestViewStoreIgnoresOldKeysAndDropsBadRows(t *testing.T) {
	ph := newViewsHarness(t)
	db := ph.store.db()
	body := `{"name":"energy","kind":"canvas","refresh_instructions":"fetch it","canvas":{"root":{"type":"metric","id":"power","label":"P","value":"1"}},"fields":[{"id":"power","type":"metric"}]}`
	if _, err := db.Exec(`INSERT INTO surface_views (name, kind, body) VALUES ('energy', 'canvas', ?), ('broken', 'canvas', '{not json')`, body); err != nil {
		t.Fatal(err)
	}
	hub := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	hub.SetViewPersister(viewStore{db: ph.store.db})
	list, err := hub.ViewSummaries()
	if err != nil || len(list) != 1 || list[0].Name != "energy" {
		t.Fatalf("list = %v, %v", list, err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM surface_views WHERE name = 'broken'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("broken row kept: %d, %v", n, err)
	}
}

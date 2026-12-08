package protocol

import (
	"encoding/json"
	"strings"
	"testing"

	"conduit/internal/surface"
)

func TestSurfaceOpWireShape(t *testing.T) {
	msg := &SurfaceOp{
		BaseMessage: BaseMessage{Type: TypeSurfaceOp, ID: "so_1"},
		SessionKey:  "sess",
		Op: surface.Op{
			Op:     surface.OpCanvasSet,
			Rev:    7,
			Canvas: &surface.Canvas{Title: "T", Root: surface.Node{"type": "divider"}},
		},
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"type":"surface_op"`, `"session_key":"sess"`, `"op":"canvas.set"`, `"rev":7`, `"canvas":{`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("frame %s is missing %s", raw, want)
		}
	}

	parsed, err := ParseMessage(raw)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := parsed.(*SurfaceOp)
	if !ok {
		t.Fatalf("parsed as %T", parsed)
	}
	if got.Rev != 7 || got.Op.Op != surface.OpCanvasSet || got.Canvas == nil || got.SessionKey != "sess" {
		t.Fatalf("round trip lost fields: %+v", got)
	}
}

func TestParseRichClientMessages(t *testing.T) {
	hello, err := ParseMessage([]byte(`{"type":"client_hello","client":"aegis-macos","capabilities":["surface.v1"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if h, ok := hello.(*ClientHello); !ok || len(h.Capabilities) != 1 || h.Capabilities[0] != CapabilitySurfaceV1 {
		t.Fatalf("hello = %#v", hello)
	}

	withTemplates, err := ParseMessage([]byte(`{"type":"client_hello","client":"aegis-macos","capabilities":["surface.v1"],"templates":[{"name":"incident","description":"d","slots":[{"name":"headline"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if h, ok := withTemplates.(*ClientHello); !ok || len(h.Templates) != 1 || h.Templates[0].Name != "incident" || len(h.Templates[0].Slots) != 1 {
		t.Fatalf("hello with templates = %#v", withTemplates)
	}

	ev, err := ParseMessage([]byte(`{"type":"surface_event","action_id":"restart","widget_id":"pods"}`))
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := ev.(*SurfaceEvent); !ok || e.ActionID != "restart" || e.WidgetID != "pods" {
		t.Fatalf("event = %#v", ev)
	}

	sync, err := ParseMessage([]byte(`{"type":"surface_sync","session_key":"s"}`))
	if err != nil {
		t.Fatal(err)
	}
	if s, ok := sync.(*SurfaceSync); !ok || s.SessionKey != "s" {
		t.Fatalf("sync = %#v", sync)
	}

	widget, err := ParseMessage([]byte(`{"type":"surface_widget","scope":"home","op":"widget.put","widget":{"id":"pods","title":"Pods","root":{"type":"metric","label":"Up","value":"3"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	w, ok := widget.(*SurfaceWidget)
	if !ok {
		t.Fatalf("widget = %#v", widget)
	}
	if w.Scope != "home" || w.Op.Op != "widget.put" || w.Widget == nil || w.Widget.ID != "pods" || w.Widget.Root["type"] != "metric" {
		t.Fatalf("widget message lost fields: %+v", w)
	}
}

// surface_widget carries the op fields inlined, exactly as surface_op does,
// so the two frames share one scene vocabulary.
func TestSurfaceWidgetWireShape(t *testing.T) {
	msg := &SurfaceWidget{
		BaseMessage: BaseMessage{Type: TypeSurfaceWidget, ID: "sw_1"},
		Scope:       "home",
		Op: surface.Op{
			Op:     surface.OpWidgetPut,
			Widget: &surface.Widget{ID: "pods", Title: "Pods", Root: surface.Node{"type": "metric", "label": "Up", "value": "3"}},
		},
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"type":"surface_widget"`, `"scope":"home"`, `"op":"widget.put"`, `"widget":{"id":"pods"`, `"title":"Pods"`, `"root":{"label":"Up","type":"metric","value":"3"}`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("frame %s is missing %s", raw, want)
		}
	}

	parsed, err := ParseMessage(raw)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := parsed.(*SurfaceWidget)
	if !ok {
		t.Fatalf("parsed as %T", parsed)
	}
	if got.Scope != "home" || got.Op.Op != surface.OpWidgetPut || got.Widget == nil || got.Widget.ID != "pods" || got.Widget.Title != "Pods" || got.Widget.Root["value"] != "3" {
		t.Fatalf("round trip lost fields: %+v", got)
	}

	// A patch carries the node inline, like surface_op does.
	patch, err := json.Marshal(&SurfaceWidget{
		BaseMessage: BaseMessage{Type: TypeSurfaceWidget},
		Op:          surface.Op{Op: surface.OpWidgetPatch, WidgetID: "pods", NodeID: "up", Node: surface.Node{"type": "metric", "value": "9"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	parsed, err = ParseMessage(patch)
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := parsed.(*SurfaceWidget); !ok || p.WidgetID != "pods" || p.NodeID != "up" || p.Node["value"] != "9" || p.Op.Op != surface.OpWidgetPatch || p.Widget != nil {
		t.Fatalf("patch round trip lost fields: %+v", parsed)
	}

	// A frame whose op is not a widget op still parses: the handler, not the
	// decoder, decides what the home screen accepts.
	remove, err := ParseMessage([]byte(`{"type":"surface_widget","op":"widget.remove","widget_id":"pods"}`))
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := remove.(*SurfaceWidget); !ok || r.WidgetID != "pods" || r.Scope != "" {
		t.Fatalf("remove = %+v", remove)
	}
}

// surface_result is the gateway's receipt for a surface_widget: it answers
// the frame by id and carries the hub's warnings, so a script can tell a
// tile that is on screen but was not saved from one that is safely stored.
func TestSurfaceResultWireShape(t *testing.T) {
	raw, err := json.Marshal(&SurfaceResult{
		BaseMessage: BaseMessage{Type: TypeSurfaceResult, ID: "sw_1"},
		Rev:         4, Delivered: 2,
		Warnings: []string{"the change is shown but could not be saved"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"type":"surface_result"`, `"id":"sw_1"`, `"rev":4`, `"delivered":2`, `"warnings":["the change is shown but could not be saved"]`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("frame %s is missing %s", raw, want)
		}
	}
	// A clean op omits the empty list rather than sending "warnings":[].
	clean, _ := json.Marshal(&SurfaceResult{BaseMessage: BaseMessage{Type: TypeSurfaceResult}, Rev: 1, Delivered: 1})
	if strings.Contains(string(clean), "warnings") || strings.Contains(string(clean), "delivered\":0") {
		t.Errorf("a clean result should omit warnings, got %s", clean)
	}
	parsed, err := ParseMessage(raw)
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := parsed.(*SurfaceResult); !ok || r.ID != "sw_1" || r.Rev != 4 || r.Delivered != 2 || len(r.Warnings) != 1 {
		t.Fatalf("round trip lost fields: %+v", parsed)
	}
	// With nothing delivered and nothing to warn about, only the envelope's
	// own fields remain: rev 0 means "changed nothing" and is left out too.
	none, _ := json.Marshal(&SurfaceResult{})
	if string(none) != `{"type":"","id":"","timestamp":"0001-01-01T00:00:00Z"}` {
		t.Errorf("empty result = %s", none)
	}
}

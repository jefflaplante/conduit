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

	place, err := ParseMessage([]byte(`{"type":"surface_place","scope":"home","widget_id":"weather","page":"energy"}`))
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := place.(*SurfacePlace); !ok || p.Scope != "home" || p.WidgetID != "weather" || p.Page != "energy" {
		t.Fatalf("place = %#v", place)
	}

	show, err := ParseMessage([]byte(`{"type":"surface_view_show","request_id":"vs_1","name":"energy","session_key":"s"}`))
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := show.(*SurfaceViewShow); !ok || v.Name != "energy" || v.SessionKey != "s" || v.RequestID != "vs_1" {
		t.Fatalf("view show = %#v", show)
	}
	shown, err := json.Marshal(&SurfaceViewShown{BaseMessage: BaseMessage{Type: TypeSurfaceViewShown, ID: "vsd_1"},
		RequestID: "vs_1", Name: "energy", SessionKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"type":"surface_view_shown","id":"vsd_1","timestamp":"0001-01-01T00:00:00Z","request_id":"vs_1","name":"energy","session_key":"s"}`; string(shown) != want {
		t.Fatalf("surface_view_shown = %s, want %s", shown, want)
	}

	views, err := json.Marshal(&SurfaceViews{BaseMessage: BaseMessage{Type: TypeSurfaceViews, ID: "sv_1"},
		Views: []surface.ViewSummary{{Name: "energy", Kind: "canvas"}}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(views), `"type":"surface_views"`) ||
		!strings.Contains(string(views), `"views":[{"name":"energy","kind":"canvas","description":""}]`) {
		t.Fatalf("surface_views = %s", views)
	}

	sync, err := ParseMessage([]byte(`{"type":"surface_sync","session_key":"s"}`))
	if err != nil {
		t.Fatal(err)
	}
	if s, ok := sync.(*SurfaceSync); !ok || s.SessionKey != "s" {
		t.Fatalf("sync = %#v", sync)
	}
}

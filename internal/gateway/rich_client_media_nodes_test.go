package gateway

import (
	"context"
	"strings"
	"testing"

	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// A client that declared surface.media.v1 is sent sliders, playheads and
// icon buttons as stored; any other is sent buttons and a still bar, on
// the home screen (op and snapshot) and in a session.
func TestMediaNodesForOlderClients(t *testing.T) {
	h := newMixerHarness(t, nil)
	older := h.listClient("older")
	older.Owner = true
	media := h.owner

	asStored := func(f string) bool {
		return strings.Contains(f, `"type":"slider"`) && strings.Contains(f, `"playhead"`) &&
			strings.Contains(f, `"icon":"pause"`) && strings.Contains(f, `"style":"round"`) && !strings.Contains(f, "vol.minus")
	}
	asLegacy := func(f string) bool {
		return !strings.Contains(f, `"slider"`) && !strings.Contains(f, "playhead") && !strings.Contains(f, `"icon":"pause"`) &&
			!strings.Contains(f, "round") && strings.Contains(f, `"action_id":"vol.minus"`) &&
			strings.Contains(f, `"action_id":"vol.plus"`) && strings.Contains(f, `"action_id":"pause"`) &&
			strings.Contains(f, `"type":"progress"`)
	}

	// A redraw after a change: one op, two forms.
	drain(older)
	drain(media)
	h.slide(media, acmeToday, "vol", num(10), "m1")
	if f := lastFrame(t, older); !asLegacy(f) || !strings.Contains(f, `"value":"Kitchen 10"`) {
		t.Errorf("home put, older client: %s", f)
	}
	// (The media client's frames were read by slide; a snapshot shows its form.)
	h.gw.sendHomeSnapshot(media)
	h.gw.sendHomeSnapshot(older)
	if f := lastFrame(t, media); !asStored(f) {
		t.Errorf("home snapshot, media client: %s", f)
	}
	if f := lastFrame(t, older); !asLegacy(f) {
		t.Errorf("home snapshot, older client: %s", f)
	}

	// A session's canvas: a playhead and an icon button are for any scene.
	const key = "tui_media_test"
	older.SetSessionKey(key)
	media.SetSessionKey(key)
	root := surface.Node{"type": "stack", "children": []interface{}{
		map[string]interface{}{"type": "progress", "value": 0.25, "playhead": map[string]interface{}{
			"position_ms": float64(30000), "duration_ms": float64(120000), "playing": false, "as_of": "2026-01-06T03:10:00Z"}},
		map[string]interface{}{"type": "action", "action_id": "next", "label": "Next", "icon": "next", "style": "round"},
	}}
	op := &surface.Op{Op: surface.OpCanvasSet, Canvas: &surface.Canvas{Title: "Now", Root: root}}
	if _, err := h.hub.Store().Apply(key, op); err != nil {
		t.Fatal(err)
	}
	if n := h.gw.deliverSurfaceOp(key, op); n != 2 {
		t.Fatalf("delivered to %d clients", n)
	}
	canvasStored := func(f string) bool { return strings.Contains(f, "playhead") && strings.Contains(f, `"icon":"next"`) }
	canvasLegacy := func(f string) bool {
		return !strings.Contains(f, "playhead") && !strings.Contains(f, `"icon"`) && !strings.Contains(f, "round") && strings.Contains(f, `"label":"Next"`)
	}
	if f := lastFrame(t, media); !canvasStored(f) {
		t.Errorf("canvas, media client: %s", f)
	}
	if f := lastFrame(t, older); !canvasLegacy(f) {
		t.Errorf("canvas, older client: %s", f)
	}
	h.gw.sendSurfaceSnapshot(media, key)
	h.gw.sendSurfaceSnapshot(older, key)
	if f := lastFrame(t, media); !canvasStored(f) {
		t.Errorf("session snapshot, media client: %s", f)
	}
	if f := lastFrame(t, older); !canvasLegacy(f) {
		t.Errorf("session snapshot, older client: %s", f)
	}

	// The stored tile is the plugin's scene, whoever was sent what.
	if _, ok := surface.FindSlider(mustHomeRoot(t, h, acmeToday), "vol"); !ok {
		t.Error("the stored tile lost its slider")
	}
}

func mustHomeRoot(t *testing.T, h *pluginTileHarness, id string) surface.Node {
	t.Helper()
	w, ok := h.hub.HomeWidget(id)
	if !ok {
		t.Fatalf("no tile %s", id)
	}
	return w.Root
}

// The buttons an older client is shown for a slider are answered from the
// stored slider: a tap is a surface_event naming <slider id>.minus or
// .plus, which is on no stored tile.
func TestLegacySliderButtons(t *testing.T) {
	h := newMixerHarness(t, nil)
	older := h.listClient("older")
	older.Owner = true

	// 0 to 50 in steps of 5: a press moves one step (a twentieth is less).
	h.gw.handleSurfaceEvent(context.Background(), older,
		&protocol.SurfaceEvent{ActionID: "vol.plus", WidgetID: acmeToday, RequestID: "b1"})
	ack := waitFrameOf(t, older, string(protocol.TypeSurfaceAck))
	if ok, _ := ack["ok"].(bool); !ok || ack["action_id"] != "vol.plus" || ack["request_id"] != "b1" {
		t.Fatalf("ack = %v", ack)
	}
	if h.level() != "25" {
		t.Fatalf("after plus the level is %s", h.level())
	}
	h.gw.handleSurfaceEvent(context.Background(), older,
		&protocol.SurfaceEvent{ActionID: "vol.minus", WidgetID: acmeToday, RequestID: "b2"})
	waitFrameOf(t, older, string(protocol.TypeSurfaceAck))
	h.gw.handleSurfaceEvent(context.Background(), older,
		&protocol.SurfaceEvent{ActionID: "vol.minus", WidgetID: acmeToday, RequestID: "b3"})
	waitFrameOf(t, older, string(protocol.TypeSurfaceAck))
	if h.level() != "15" || h.storedSlider(acmeToday) != 15 {
		t.Fatalf("after two minus the level is %s", h.level())
	}
	if !strings.Contains(h.calls(), `"args":{"level":15,"room":"Kitchen"}`) {
		t.Fatalf("calls = %s", h.calls())
	}

	// No slider behind the id: an ordinary stale action.
	drain(older)
	h.gw.handleSurfaceEvent(context.Background(), older,
		&protocol.SurfaceEvent{ActionID: "treble.plus", WidgetID: acmeToday, RequestID: "b4"})
	if res := waitFrameOf(t, older, string(protocol.TypeErrorResponse)); res["code"] != "stale_action" {
		t.Fatalf("an unknown step = %v", res)
	}
}

// The hello sets the capability, and gateway_info offers it.
func TestMediaCapabilityNegotiated(t *testing.T) {
	ph := newPagesHarness(t)
	c := ph.connect("c", true)
	if c.MediaNodesCapable() {
		t.Fatal("capable before the hello")
	}
	ph.gw.handleClientHello(c, &protocol.ClientHello{Client: "test", Capabilities: []string{protocol.CapabilitySurfaceV1, protocol.CapabilitySurfaceMediaV1}})
	if !c.MediaNodesCapable() {
		t.Error("the hello did not set the capability")
	}
	if info := ph.gw.gatewayInfo(c); !hasCapability(info.Supports, protocol.CapabilitySurfaceMediaV1) {
		t.Errorf("gateway_info.supports = %v", info.Supports)
	}
	ph.gw.handleClientHello(c, &protocol.ClientHello{Client: "test", Capabilities: []string{protocol.CapabilitySurfaceV1}})
	if c.MediaNodesCapable() {
		t.Error("a hello without the capability left it set")
	}
}

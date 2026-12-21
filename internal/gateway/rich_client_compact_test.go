package gateway

import (
	"strings"
	"testing"

	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// A row with a link and a small round button.
func compactRow() surface.Node {
	return surface.Node{"type": "stack", "axis": "h", "wrap": true, "children": []interface{}{
		map[string]interface{}{"type": "action", "action_id": "go", "label": "Go", "style": "link"},
		map[string]interface{}{"type": "action", "action_id": "room", "label": "Kitchen: idle", "icon": "speaker",
			"style": "round", "size": "s", "on": true},
	}}
}

// A client that declared surface.compact.v1 is sent links and small round
// buttons as stored; any other is sent plain and usual-size buttons, on
// the home screen and in a session.
func TestCompactForOlderClients(t *testing.T) {
	ph := newPagesHarness(t)
	older := ph.connect("older", true)
	older.setMediaNodesCapable(true)
	compact := ph.connect("compact", true)
	compact.setMediaNodesCapable(true)
	compact.setCompactCapable(true)

	if _, err := ph.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "rooms", Title: "Rooms", Root: compactRow()}}); err != nil {
		t.Fatal(err)
	}
	asStored := func(f string) bool {
		return strings.Contains(f, `"style":"link"`) && strings.Contains(f, `"size":"s"`) && strings.Contains(f, `"wrap":true`)
	}
	legacy := func(f string) bool {
		return !strings.Contains(f, `"link"`) && !strings.Contains(f, `"size"`) && !strings.Contains(f, `"wrap"`) &&
			!strings.Contains(f, `"on":true`) && strings.Contains(f, `"style":"round"`)
	}
	if f := lastFrame(t, compact); !asStored(f) {
		t.Errorf("home put, compact client: %s", f)
	}
	if f := lastFrame(t, older); !legacy(f) {
		t.Errorf("home put, older client: %s", f)
	}
	ph.gw.sendHomeSnapshot(compact)
	ph.gw.sendHomeSnapshot(older)
	if f := lastFrame(t, compact); !asStored(f) {
		t.Errorf("home snapshot, compact client: %s", f)
	}
	if f := lastFrame(t, older); !legacy(f) {
		t.Errorf("home snapshot, older client: %s", f)
	}

	const key = "tui_compact_test"
	older.SetSessionKey(key)
	compact.SetSessionKey(key)
	op := &surface.Op{Op: surface.OpCanvasSet, Canvas: &surface.Canvas{Title: "Rooms", Root: compactRow()}}
	if _, err := ph.hub.Store().Apply(key, op); err != nil {
		t.Fatal(err)
	}
	if n := ph.gw.deliverSurfaceOp(key, op); n != 2 {
		t.Fatalf("delivered to %d clients", n)
	}
	if f := lastFrame(t, compact); !asStored(f) {
		t.Errorf("canvas, compact client: %s", f)
	}
	if f := lastFrame(t, older); !legacy(f) {
		t.Errorf("canvas, older client: %s", f)
	}
	ph.gw.sendSurfaceSnapshot(older, key)
	if f := lastFrame(t, older); !legacy(f) {
		t.Errorf("session snapshot, older client: %s", f)
	}
}

// The hello sets the capability, and gateway_info offers it.
func TestCompactCapabilityNegotiated(t *testing.T) {
	ph := newPagesHarness(t)
	c := ph.connect("c", true)
	ph.gw.handleClientHello(c, &protocol.ClientHello{Client: "test", Capabilities: []string{protocol.CapabilitySurfaceV1, protocol.CapabilitySurfaceCompactV1}})
	if !c.CompactCapable() {
		t.Error("the hello did not set the capability")
	}
	if info := ph.gw.gatewayInfo(c); !hasCapability(info.Supports, protocol.CapabilitySurfaceCompactV1) {
		t.Errorf("gateway_info.supports = %v", info.Supports)
	}
	ph.gw.handleClientHello(c, &protocol.ClientHello{Client: "test", Capabilities: []string{protocol.CapabilitySurfaceV1}})
	if c.CompactCapable() {
		t.Error("a hello without the capability left it set")
	}
}

package gateway

import (
	"strings"
	"testing"

	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// A 1 x 5 board that reads HELLO.
func helloBoard() surface.Node {
	return surface.Node{"type": "flapboard", "id": "board", "rows": float64(1), "cols": float64(5),
		"cells": []interface{}{[]interface{}{float64(8), float64(5), float64(12), float64(12), float64(15)}}}
}

func lastFrame(t *testing.T, c *Client) string {
	t.Helper()
	fs := frames(c)
	if len(fs) == 0 {
		t.Fatal("no frame was sent")
	}
	return fs[len(fs)-1]
}

// A client that declared surface.flap.v1 is sent a flapboard as stored;
// any other is sent its rows as text, on the home screen and in a session.
func TestFlapboardForOlderClients(t *testing.T) {
	ph := newPagesHarness(t)
	older := ph.connect("older", true)
	flap := ph.connect("flap", true)
	flap.setFlapCapable(true)

	if _, err := ph.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "board", Title: "On the board", Root: helloBoard()}}); err != nil {
		t.Fatal(err)
	}
	asStored := func(f string) bool {
		return strings.Contains(f, `"type":"flapboard"`) && strings.Contains(f, `"cells":[[8,5,12,12,15]]`)
	}
	asText := func(f string) bool {
		return !strings.Contains(f, "flapboard") && strings.Contains(f, `"style":"mono"`) && strings.Contains(f, `"value":"HELLO"`) && strings.Contains(f, `"id":"board"`)
	}
	if f := lastFrame(t, flap); !asStored(f) {
		t.Errorf("home put, flap client: %s", f)
	}
	if f := lastFrame(t, older); !asText(f) {
		t.Errorf("home put, older client: %s", f)
	}

	ph.gw.sendHomeSnapshot(flap)
	ph.gw.sendHomeSnapshot(older)
	if f := lastFrame(t, flap); !asStored(f) {
		t.Errorf("home snapshot, flap client: %s", f)
	}
	if f := lastFrame(t, older); !asText(f) {
		t.Errorf("home snapshot, older client: %s", f)
	}

	// A session's canvas, delivered and as a snapshot.
	const key = "tui_flap_test"
	older.SetSessionKey(key)
	flap.SetSessionKey(key)
	op := &surface.Op{Op: surface.OpCanvasSet, Canvas: &surface.Canvas{Title: "Board", Root: helloBoard()}}
	if _, err := ph.hub.Store().Apply(key, op); err != nil {
		t.Fatal(err)
	}
	if n := ph.gw.deliverSurfaceOp(key, op); n != 2 {
		t.Fatalf("delivered to %d clients", n)
	}
	if f := lastFrame(t, flap); !asStored(f) {
		t.Errorf("canvas, flap client: %s", f)
	}
	if f := lastFrame(t, older); !asText(f) {
		t.Errorf("canvas, older client: %s", f)
	}
	ph.gw.sendSurfaceSnapshot(flap, key)
	ph.gw.sendSurfaceSnapshot(older, key)
	if f := lastFrame(t, flap); !asStored(f) {
		t.Errorf("session snapshot, flap client: %s", f)
	}
	if f := lastFrame(t, older); !asText(f) {
		t.Errorf("session snapshot, older client: %s", f)
	}

	// The stored tile is the board, whoever was sent what.
	if w, ok := ph.hub.HomeWidget("board"); !ok || w.Root["type"] != "flapboard" {
		t.Errorf("stored tile: %+v", w)
	}
}

// The hello sets the capability, and gateway_info offers it.
func TestFlapCapabilityNegotiated(t *testing.T) {
	ph := newPagesHarness(t)
	c := ph.connect("c", true)
	if c.FlapCapable() {
		t.Fatal("capable before the hello")
	}
	ph.gw.handleClientHello(c, &protocol.ClientHello{Client: "test", Capabilities: []string{protocol.CapabilitySurfaceV1, protocol.CapabilitySurfaceFlapV1}})
	if !c.FlapCapable() {
		t.Error("the hello did not set the capability")
	}
	if info := ph.gw.gatewayInfo(c); !hasCapability(info.Supports, protocol.CapabilitySurfaceFlapV1) {
		t.Errorf("gateway_info.supports = %v", info.Supports)
	}
	ph.gw.handleClientHello(c, &protocol.ClientHello{Client: "test", Capabilities: []string{protocol.CapabilitySurfaceV1}})
	if c.FlapCapable() {
		t.Error("a hello without the capability left it set")
	}
}

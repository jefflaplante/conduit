package gateway

import (
	"strings"
	"testing"

	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// A client that declared surface.bars.v1 is sent bars and limits as
// stored; any other is sent the scene without them.
func TestBarsForOlderClients(t *testing.T) {
	ph := newPagesHarness(t)
	older, bars := ph.connect("older", true), ph.connect("bars", true)
	ph.gw.handleClientHello(bars, &protocol.ClientHello{Client: "test", Capabilities: []string{protocol.CapabilitySurfaceV1, protocol.CapabilitySurfaceBarsV1}})
	if !bars.BarsCapable() || older.BarsCapable() {
		t.Fatal("the hello decides the capability")
	}
	if info := ph.gw.gatewayInfo(bars); !hasCapability(info.Supports, protocol.CapabilitySurfaceBarsV1) {
		t.Errorf("gateway_info.supports = %v", info.Supports)
	}
	older.setMediaNodesCapable(true)
	bars.setMediaNodesCapable(true)
	bars.setHomeCapable(true)
	root := surface.Node{"type": "chart", "kind": "bar", "stacked": true, "limit": map[string]interface{}{"value": 9.0},
		"series": []interface{}{map[string]interface{}{"values": []interface{}{1.0}}, map[string]interface{}{"values": []interface{}{2.0}}}}
	if _, err := ph.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "v", Title: "V", Root: root}}); err != nil {
		t.Fatal(err)
	}
	if f := lastFrame(t, bars); !strings.Contains(f, `"stacked":true`) || !strings.Contains(f, `"limit"`) {
		t.Errorf("bars client: %s", f)
	}
	if f := lastFrame(t, older); strings.Contains(f, `"stacked"`) || strings.Contains(f, `"limit"`) || !strings.Contains(f, `[3]`) {
		t.Errorf("older client: %s", f)
	}
}

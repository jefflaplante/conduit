package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// Low(8): a member's connection sends every owner-only frame type; each is
// refused or ignored, nothing on the owner's side changes, and no frame
// sent to the member carries owner data.
func TestMemberWS_OwnerOnlyFramesHaveNoEffect(t *testing.T) {
	ph := newPagesHarness(t)
	gw, hub := ph.gw, ph.hub
	enableTestMembers(t, gw, "m_ana")
	if _, err := hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{
		ID: "owner-tile", Title: "CANARY-OWNER-TILE",
		Root: surface.Node{"type": "metric", "id": "now", "label": "CANARY-OWNER-METRIC", "value": "1"},
	}}); err != nil {
		t.Fatal(err)
	}
	homeState := func() string {
		snap, err := hub.HomeSnapshot()
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(snap)
		return string(raw)
	}
	before := homeState()

	const sharedName = "aegis-frames-test"
	m := newMemberWSClient("member-conn", "m_ana")
	gw.ws.ClientMu.Lock()
	gw.ws.Clients[m.ID] = m
	gw.ws.ClientMu.Unlock()

	gw.handleClientHello(m, &protocol.ClientHello{
		Client: sharedName,
		Capabilities: []string{protocol.CapabilitySurfaceV1, protocol.CapabilitySurfaceHomeV1,
			protocol.CapabilitySurfaceHomePagesV1, protocol.CapabilitySurfaceViewsV1, protocol.CapabilityEntities,
			protocol.CapabilitySessionInfoV1},
		Tools: []surface.ClientTool{{Name: "notify", Summary: "member-declared tool", Deliver: "all"}},
	})
	t.Cleanup(func() { surface.DeclareClientTools(sharedName, nil) })
	if m.HomeCapable() || m.ViewsCapable() || m.EntitiesCapable() {
		t.Fatalf("member got owner capabilities: home=%v views=%v entities=%v", m.HomeCapable(), m.ViewsCapable(), m.EntitiesCapable())
	}
	if lines := surface.ClientToolLines([]string{sharedName}); len(lines) != 0 {
		t.Fatalf("a member declared client tools: %v", lines)
	}

	gw.handleSurfaceSync(m, &protocol.SurfaceSync{Scope: surface.HomeScope})
	gw.handleSurfacePlace(m, &protocol.SurfacePlace{WidgetID: "owner-tile", Page: "2"})
	gw.handleSurfaceDismiss(m, &protocol.SurfaceDismiss{WidgetID: "owner-tile"})
	gw.handleEntityCommand(m, &protocol.EntityCommand{RequestID: "r1", Entity: "light.kitchen_ceiling", Action: "toggle"})
	gw.handleSurfaceViewShow(m, &protocol.SurfaceViewShow{RequestID: "r2", Name: "owner-view", SessionKey: "telegram_owner"})
	gw.handleClientResult(m, &protocol.ClientResult{CallID: "c1", OK: true})
	gw.handleWebSocketSessionSwitch(m, &protocol.SessionSwitch{Action: "list", UserID: "42"})
	gw.handleWebSocketSessionSwitch(m, &protocol.SessionSwitch{Action: "create", UserID: "principal:m_bo"})
	gw.handleWebSocketCommandFromChat(context.Background(), m, "ws", "principal:m_ana", "", "/model opus")
	gw.handleWebSocketCommandFromChat(context.Background(), m, "ws", "principal:m_ana", "", "/topic work")

	if after := homeState(); after != before {
		t.Fatalf("the owner's home screen changed:\nbefore %s\nafter  %s", before, after)
	}
	for {
		select {
		case raw := <-m.Send:
			if strings.Contains(string(raw), "CANARY") || strings.Contains(string(raw), "owner-tile") {
				t.Fatalf("owner data reached the member: %s", raw)
			}
			continue
		default:
		}
		break
	}
}

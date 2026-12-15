package gateway

import (
	"database/sql"
	"testing"

	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// A client that declared surface.health.v1 is sent rings as stored; the
// others are sent gauges. Invented figures.
func TestHealthNodesGoOutByCapability(t *testing.T) {
	gw, _, _ := newTestGatewayWithRouter(t)
	db := openHomeDB(t)
	hub := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	hub.SetHomePersister(homeStore{db: func() *sql.DB { return db }})
	hub.SetRefreshScheduler(nopRefresher{})
	gw.surface = hub
	rings := surface.Node{"type": "rings", "rings": []interface{}{
		map[string]interface{}{"label": "Move", "value": 460.0, "goal": 500.0},
	}}
	if _, err := hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "today", Title: "Today", Root: rings}}); err != nil {
		t.Fatal(err)
	}

	client := func(name string, health bool) *Client {
		c := newTestWSClient(name)
		c.setSurfaceCapable(true)
		c.setHomeCapable(true)
		c.setHealthCapable(health)
		return c
	}
	rootType := func(c *Client) string {
		t.Helper()
		msg := drainClientMessage(t, c)
		var w map[string]interface{}
		if one, ok := msg["widget"].(map[string]interface{}); ok {
			w = one
		} else if all, ok := msg["widgets"].([]interface{}); ok && len(all) > 0 {
			w, _ = all[0].(map[string]interface{})
		}
		root, _ := w["root"].(map[string]interface{})
		typ, _ := root["type"].(string)
		return typ
	}

	newer, older := client("newer", true), client("older", false)
	gw.ws.ClientMu.Lock()
	gw.ws.Clients[newer.ID], gw.ws.Clients[older.ID] = newer, older
	gw.ws.ClientMu.Unlock()
	gw.sendHomeSnapshot(newer)
	gw.sendHomeSnapshot(older)
	if got := rootType(newer); got != "rings" {
		t.Fatalf("a health client's snapshot has %q, want rings", got)
	}
	if got := rootType(older); got != "grid" {
		t.Fatalf("an older client's snapshot has %q, want grid", got)
	}

	// A change to the tile reaches each in its own form.
	if _, err := hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "today", Title: "Today, again", Root: rings}}); err != nil {
		t.Fatal(err)
	}
	gw.deliverHomeOp(surface.HomeChange{
		Paged:  &surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "today", Root: rings}},
		Legacy: &surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "today", Root: rings}},
	})
	if a, b := rootType(newer), rootType(older); a != "rings" || b != "grid" {
		t.Fatalf("a home op went out as %q and %q, want rings and grid", a, b)
	}
	if rings["type"] != "rings" {
		t.Fatal("the stored scene was changed")
	}

	// A session's surface: the same two forms.
	for _, c := range []*Client{newer, older} {
		c.SetSessionKey("s1")
	}
	gw.deliverSurfaceOp("s1", &surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "w", Root: rings}})
	if a, b := rootType(newer), rootType(older); a != "rings" || b != "grid" {
		t.Fatalf("a session op went out as %q and %q, want rings and grid", a, b)
	}

	// The capability is read from the hello.
	hello := newTestWSClient("hello")
	hello.Owner = true
	gw.handleClientHello(hello, &protocol.ClientHello{Client: "test", Capabilities: []string{
		protocol.CapabilitySurfaceV1, protocol.CapabilitySurfaceHomeV1, protocol.CapabilitySurfaceHealthV1}})
	if !hello.HealthCapable() {
		t.Fatal("surface.health.v1 in the hello was not taken")
	}
	plain := newTestWSClient("plain")
	plain.Owner = true
	gw.handleClientHello(plain, &protocol.ClientHello{Client: "test", Capabilities: []string{protocol.CapabilitySurfaceV1, protocol.CapabilitySurfaceHomeV1}})
	if plain.HealthCapable() {
		t.Fatal("a client that did not declare it is health capable")
	}
}

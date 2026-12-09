package gateway

import (
	"reflect"
	"testing"

	"conduit/internal/entities"
	"conduit/internal/protocol"
	"conduit/internal/surface"
)

var canvasAndHome = []string{"alarm_control_panel.house", "cover.garage_door", "light.kitchen_ceiling",
	"lock.front_door", "sensor.water_flow", "switch.desk_lamp"}

// A capable owner client gets a snapshot of its canvas and the home
// screen after client_hello, with the contract's entry shape.
func TestEntitySnapshotAfterHello(t *testing.T) {
	eh := newEntityHarness(t, true)
	c := eh.client(t, "owner", eh.key)
	m := eh.entityFrame(t, c)
	if m["snapshot"] != true || !reflect.DeepEqual(frameIDs(m), canvasAndHome) {
		t.Fatalf("snapshot = %v ids %v", m["snapshot"], frameIDs(m))
	}
	es := frameEntities(m)
	light := es["light.kitchen_ceiling"]
	if light["domain"] != "light" || light["name"] != "Kitchen ceiling" || light["state"] != "off" ||
		light["controllable"] != true || light["tier"] != "direct" || light["available"] != true {
		t.Fatalf("light = %v", light)
	}
	if es["cover.garage_door"]["tier"] != "confirm" || es["lock.front_door"]["tier"] != "locked" || es["sensor.water_flow"]["controllable"] != false {
		t.Fatalf("tiers: %v", es)
	}
	// A second hello asks again.
	eh.gw.helloEntities(c, true)
	if m := eh.entityFrame(t, c); m["snapshot"] != true {
		t.Fatalf("second hello: %v", m)
	}
	eh.noEntityFrame(t, c)
}

// Non-owner and non-capable clients get no entity frames, and their
// commands are denied without a publish.
func TestEntityCapabilityGating(t *testing.T) {
	eh := newEntityHarness(t, true)
	guest := newTestWSClient("guest")
	guest.Owner = false
	guest.setSurfaceCapable(true)
	guest.SetSessionKey(eh.key)
	eh.gw.helloEntities(guest, true)
	plain := newTestWSClient("plain")
	plain.setSurfaceCapable(true)
	plain.SetSessionKey(eh.key)
	eh.gw.helloEntities(plain, false)
	noSurface := newTestWSClient("nosurface")
	noSurface.SetSessionKey(eh.key)
	eh.gw.helloEntities(noSurface, true)
	for _, c := range []*Client{guest, plain, noSurface} {
		if c.EntitiesCapable() {
			t.Fatalf("%s is entities-capable", c.ID)
		}
		eh.noEntityFrame(t, c)
		r := eh.command(t, c, entityCmd("ec_1", "light.kitchen_ceiling", "turn_on", "", "", ""))
		wantEntityResult(t, r, "ec_1", "light.kitchen_ceiling", "denied")
	}
	if pubs := eh.mqtt.published(); len(pubs) != 0 {
		t.Fatalf("published %+v", pubs)
	}
}

func TestEntitySnapshotAfterSurfaceSync(t *testing.T) {
	eh := newEntityHarness(t, true)
	c := eh.client(t, "owner", eh.key)
	eh.entityFrame(t, c)
	eh.gw.handleSurfaceSync(c, &protocol.SurfaceSync{SessionKey: eh.key})
	if m := eh.entityFrame(t, c); m["snapshot"] != true || len(frameIDs(m)) != len(canvasAndHome) {
		t.Fatalf("after sync: %v", m)
	}
	eh.gw.handleSurfaceSync(c, &protocol.SurfaceSync{Scope: surface.HomeScope})
	if m := eh.entityFrame(t, c); m["snapshot"] != true {
		t.Fatalf("after home sync: %v", m)
	}
}

// A scene op that changes the set brings a snapshot; one that does not,
// nothing.
func TestEntitySnapshotAfterSceneOps(t *testing.T) {
	eh := newEntityHarness(t, true)
	c := eh.client(t, "owner", eh.key)
	eh.entityFrame(t, c)

	eh.setCanvas(t, eh.key, "light.kitchen_ceiling", "switch.not_there_yet")
	m := eh.entityFrame(t, c)
	if want := []string{"light.kitchen_ceiling", "switch.desk_lamp", "switch.not_there_yet"}; m["snapshot"] != true || !reflect.DeepEqual(frameIDs(m), want) {
		t.Fatalf("after add: %v", frameIDs(m))
	}
	if ph := frameEntities(m)["switch.not_there_yet"]; ph["state"] != "unknown" || ph["available"] != false || ph["controllable"] != false || ph["name"] != "" {
		t.Fatalf("placeholder = %v", ph)
	}

	// Same entities, other text: no frame.
	if _, err := eh.gw.surface.Apply(eh.key, &surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "note", Root: surface.Node{"type": "text", "value": "hi"}}}); err != nil {
		t.Fatal(err)
	}
	eh.noEntityFrame(t, c)

	// Everything gone: an empty snapshot.
	eh.setCanvas(t, eh.key)
	if _, err := eh.gw.surface.ApplyHome(&surface.Op{Op: surface.OpWidgetRemove, WidgetID: "lamp"}); err != nil {
		t.Fatal(err)
	}
	m = eh.entityFrame(t, c)
	if m["snapshot"] != true || len(frameIDs(m)) != 0 {
		t.Fatalf("empty: %v", m)
	}
	if list, ok := m["entities"].([]interface{}); !ok || len(list) != 0 {
		t.Fatalf("empty snapshot entities = %#v, want []", m["entities"])
	}
}

func TestEntitySnapshotAfterHomeTileHiddenOrDismissed(t *testing.T) {
	eh := newEntityHarness(t, true)
	eh.gw.surface.SetRefreshScheduler(nopRefresher{})
	c := eh.client(t, "owner", "")
	if m := eh.entityFrame(t, c); !reflect.DeepEqual(frameIDs(m), []string{"switch.desk_lamp"}) {
		t.Fatalf("home only: %v", frameIDs(m))
	}
	put := func(w *surface.Widget) {
		t.Helper()
		if _, err := eh.gw.surface.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: w}); err != nil {
			t.Fatal(err)
		}
	}
	put(&surface.Widget{ID: "lamp", Hidden: true, Root: entityRoot("switch.desk_lamp")})
	if m := eh.entityFrame(t, c); len(frameIDs(m)) != 0 {
		t.Fatalf("hidden: %v", frameIDs(m))
	}
	put(&surface.Widget{ID: "garage", Refresh: &surface.Refresh{Every: "1h", Instructions: "x"}, Root: entityRoot("cover.garage_door")})
	if m := eh.entityFrame(t, c); !reflect.DeepEqual(frameIDs(m), []string{"cover.garage_door"}) {
		t.Fatalf("garage tile: %v", frameIDs(m))
	}
	if _, _, err := eh.gw.surface.DismissHome("garage"); err != nil {
		t.Fatal(err)
	}
	if m := eh.entityFrame(t, c); len(frameIDs(m)) != 0 {
		t.Fatalf("dismissed: %v", frameIDs(m))
	}
}

// Only the active session counts: switching moves what the client is
// shown, and a session it merely watches is not shown.
func TestEntityShownSetFollowsTheActiveSession(t *testing.T) {
	eh := newEntityHarness(t, true)
	eh.setCanvas(t, eh.other, "switch.not_there_yet")
	c := eh.client(t, "owner", eh.key)
	eh.entityFrame(t, c)
	c.SetSessionKey(eh.other)
	m := eh.entityFrame(t, c)
	if m["snapshot"] != true || !reflect.DeepEqual(frameIDs(m), []string{"switch.desk_lamp", "switch.not_there_yet"}) {
		t.Fatalf("after switch: %v", frameIDs(m))
	}
	// The old session is now only watched: its entities are not pushed.
	if !c.Watches(eh.key) {
		t.Fatal("fixture: the old session should still be watched")
	}
	eh.h.handleMessage("zigbee2mqtt/Kitchen ceiling", []byte(`{"state":"ON"}`), false)
	eh.waitPending(t, "light.kitchen_ceiling", "on")
	eh.noEntityFrame(t, c)
	// Back again: a snapshot with the first session's entities.
	c.SetSessionKey(eh.key)
	if m := eh.entityFrame(t, c); m["snapshot"] != true || frameEntities(m)["light.kitchen_ceiling"]["state"] != "on" {
		t.Fatalf("after switching back: %v", m)
	}
}

// A change reaches only the clients shown that entity, as a delta.
func TestEntityDeltaOnlyToClientsShownIt(t *testing.T) {
	eh := newEntityHarness(t, true)
	a := eh.client(t, "a", eh.key)
	b := eh.client(t, "b", eh.other)
	b.setHomeCapable(false)
	eh.gw.helloEntities(b, true)
	eh.entityFrame(t, a)
	if m := eh.entityFrame(t, b); len(frameIDs(m)) != 0 {
		t.Fatalf("b shown %v", frameIDs(m))
	}

	eh.h.handleMessage("zigbee2mqtt/Kitchen ceiling", []byte(`{"state":"ON","brightness":127}`), false)
	m := eh.entityFrame(t, a)
	if m["snapshot"] != nil || !reflect.DeepEqual(frameIDs(m), []string{"light.kitchen_ceiling"}) {
		t.Fatalf("delta = %v", m)
	}
	if l := frameEntities(m)["light.kitchen_ceiling"]; l["state"] != "on" {
		t.Fatalf("light = %v", l)
	}
	eh.noEntityFrame(t, b)
}

// Many changes within one tick are one frame with the latest state.
func TestEntityDeltasCoalesce(t *testing.T) {
	eh := newEntityHarness(t, true)
	c := eh.client(t, "owner", eh.key)
	eh.entityFrame(t, c)
	for _, s := range []string{"ON", "OFF", "ON", "OFF"} {
		eh.h.handleMessage("zigbee2mqtt/Kitchen ceiling", []byte(`{"state":"`+s+`"}`), false)
	}
	eh.h.handleMessage("zigbee2mqtt/Kitchen ceiling", []byte(`{"state":"ON","brightness":254}`), false)
	// The registry dispatches in order: once the last view is pending,
	// every earlier one has been folded into it.
	eh.waitPendingFn(t, "light.kitchen_ceiling", func(e entities.Entity) bool { return e.Attributes["brightness"] != nil })
	m := eh.entityFrame(t, c)
	es := frameEntities(m)
	if len(es) != 1 || es["light.kitchen_ceiling"]["state"] != "on" {
		t.Fatalf("coalesced = %v", m)
	}
	eh.noEntityFrame(t, c)
}

// A registry resync, or too many pending changes, sends every client a
// snapshot.
func TestEntityResyncSendsSnapshots(t *testing.T) {
	eh := newEntityHarness(t, true)
	a := eh.client(t, "a", eh.key)
	b := eh.client(t, "b", eh.other)
	eh.entityFrame(t, a)
	eh.entityFrame(t, b)
	eh.h.push.onChange(entities.Change{Resync: true, Entities: eh.h.reg.List(entities.Filter{})})
	for _, c := range []*Client{a, b} {
		if m := eh.entityFrame(t, c); m["snapshot"] != true {
			t.Fatalf("%s: %v", c.ID, m)
		}
	}

	many := make([]entities.Entity, 0, maxPendingEntityChanges+1)
	for i := 0; i <= maxPendingEntityChanges; i++ {
		many = append(many, entities.Placeholder("sensor.n"+letters(i)))
	}
	eh.h.push.onChange(entities.Change{Entities: many})
	if m := eh.entityFrame(t, a); m["snapshot"] != true {
		t.Fatalf("overflow: %v", m["snapshot"])
	}
}

// letters spells i in the letters a-j, for unique valid entity ids.
func letters(i int) string {
	const digits = "abcdefghij"
	s := ""
	for {
		s = string(digits[i%10]) + s
		i /= 10
		if i == 0 {
			return s
		}
	}
}

// A frame that cannot be queued is not lost: the client gets a snapshot
// later, and is not disconnected for it.
func TestEntitySlowClientGetsSnapshotLater(t *testing.T) {
	eh := newEntityHarness(t, true)
	c := eh.client(t, "owner", eh.key)
	eh.entityFrame(t, c)
	for len(c.Send) < cap(c.Send) {
		c.Send <- []byte(`{"type":"filler"}`)
	}
	eh.h.handleMessage("zigbee2mqtt/Kitchen ceiling", []byte(`{"state":"ON"}`), false)
	eh.waitPending(t, "light.kitchen_ceiling", "on")
	eh.h.push.tick() // the delta does not fit
	for len(c.Send) > 0 {
		<-c.Send
	}
	m := eh.entityFrame(t, c)
	if m["snapshot"] != true || frameEntities(m)["light.kitchen_ceiling"]["state"] != "on" {
		t.Fatalf("after overflow: %v", m)
	}
	if c.Gone() {
		t.Fatal("client was disconnected")
	}
}

// Removed entities arrive as placeholders in a delta.
func TestEntityRemovalIsAPlaceholderDelta(t *testing.T) {
	eh := newEntityHarness(t, true)
	c := eh.client(t, "owner", eh.key)
	eh.entityFrame(t, c)
	if err := eh.h.reg.Apply("test_alarm", nil, []string{"alarm_control_panel.house"}); err != nil {
		t.Fatal(err)
	}
	eh.waitPending(t, "alarm_control_panel.house", "unknown")
	m := eh.entityFrame(t, c)
	if a := frameEntities(m)["alarm_control_panel.house"]; m["snapshot"] != nil || a["available"] != false || a["state"] != "unknown" {
		t.Fatalf("removal = %v", m)
	}
}

func TestEntityPusherStopsCleanly(t *testing.T) {
	eh := newEntityHarness(t, true)
	eh.h.push.start()
	eh.h.stop()
	eh.h.stop() // twice is fine
	select {
	case <-eh.h.reg.Done():
	default:
		t.Fatal("registry dispatcher still running")
	}
}

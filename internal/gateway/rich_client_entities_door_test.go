package gateway

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"conduit/internal/entities"
	"conduit/internal/entities/ha"
	"conduit/internal/members"
	"conduit/internal/protocol"
	"conduit/internal/tools/types"
)

const (
	haGate   = "button.side_gate_unlock"
	haAlley  = "button.alley_unlock"
	haDoorOf = "binary_sensor.side_gate"
)

// addHADoors gives the harness two invented UniFi Access doors, the first
// on the allow list, and the switch that would open them all.
func addHADoors(t *testing.T, hh *haHarness) {
	t.Helper()
	pol, err := entities.NewPolicy(entities.ControlConfig{Allow: []string{haGate}})
	if err != nil {
		t.Fatal(err)
	}
	hh.h.reg.SetPolicy(pol)
	const p = "unifi_access"
	regs := ha.Registries{Generation: hh.w.src.RegistryGeneration(), Entries: []ha.RegistryEntry{
		{EntityID: haGate, UniqueID: "d1-unlock", Platform: p, DeviceID: "gate"},
		{EntityID: haDoorOf, UniqueID: "d1-access_door_dps", Platform: p, DeviceID: "gate"},
		{EntityID: haAlley, UniqueID: "d2-unlock", Platform: p, DeviceID: "alley"},
		{EntityID: "switch.access_evacuation", UniqueID: "hub-evacuation", Platform: p, DeviceID: "hub"},
	}, Devices: []ha.Device{{ID: "gate", Name: "Side gate"}, {ID: "alley", Name: "Alley"}, {ID: "hub", Name: "UniFi Access"}}}
	if err := hh.w.src.SetRegistries(regs); err != nil {
		t.Fatal(err)
	}
	if err := hh.w.src.HandleStates([]ha.StateEvent{
		{EntityID: haGate, State: "unknown"}, {EntityID: haAlley, State: "unknown"},
		{EntityID: haDoorOf, State: "off", Attributes: map[string]any{"device_class": "door"}},
		{EntityID: "switch.access_evacuation", State: "off"},
	}); err != nil {
		t.Fatal(err)
	}
	hh.setCanvas(t, hh.key, haGate, haAlley, haDoorOf)
}

// A door is one thing with one action. Unlocking asks first, each
// confirmation is one press, and belongs to the connection that asked.
func TestHADoorUnlock(t *testing.T) {
	hh := newHAHarness(t, false)
	addHADoors(t, hh)
	c, d := hh.client(t, "mac", hh.key), hh.client(t, "phone", hh.key)
	got := frameEntities(hh.entityFrame(t, c))
	if e := got[haGate]; e == nil || e["name"] != "Side gate" || e["domain"] != "button" || e["state"] != "closed" || e["tier"] != "locked" ||
		e["controllable"] != true || !reflect.DeepEqual(e["capabilities"], []interface{}{"unlock"}) {
		t.Fatalf("door %v", e)
	}
	if e := got[haAlley]; e == nil || e["controllable"] != false || e["state"] != "unknown" {
		t.Fatalf("door that is not allowed %v", e)
	}
	r := hh.command(t, c, entityCmd("a1", haGate, "unlock", "", "", ""))
	tok, _ := r["confirm_token"].(string)
	if r["needs"] != "confirm" || r["prompt"] != "Unlock “Side gate” ("+haGate+")?" || tok == "" {
		t.Fatalf("first step %v", r)
	}
	if r := hh.command(t, d, entityCmd("b1", haGate, "unlock", "", tok, "")); r["needs"] != "confirm" {
		t.Fatalf("another connection's token: %v", r)
	}
	// Tried there, it is spent.
	tok = confirmStep(t, hh.entityHarness, c, "a1b", haGate, "unlock", "", "confirm")
	if n := len(hh.caller.recorded()); n != 0 {
		t.Fatalf("%d calls before a confirmation", n)
	}
	wantEntityResult(t, hh.command(t, c, entityCmd("a2", haGate, "unlock", "", tok, "")), "a2", haGate, "ok")
	if r := hh.command(t, c, entityCmd("a3", haGate, "unlock", "", tok, "")); r["needs"] != "confirm" {
		t.Fatalf("a used token: %v", r)
	}
	wantEntityResult(t, hh.command(t, c, entityCmd("a4", haAlley, "unlock", "", "", "")), "a4", haAlley, "not_controllable")
	for _, action := range []string{"lock", "run", "toggle", "open"} {
		wantEntityResult(t, hh.command(t, c, entityCmd("a5", haGate, action, "", "", "")), "a5", haGate, "invalid")
	}
	calls := hh.caller.recorded()
	if len(calls) != 1 || calls[0].domain != "button" || calls[0].service != "press" ||
		!reflect.DeepEqual(calls[0].data, map[string]any{"entity_id": haGate}) {
		t.Fatalf("calls %+v", calls)
	}
}

// The agent unlocks a door only with an approval in a live turn, and its
// own configuration tool cannot loosen that.
func TestHADoorAndTheAgent(t *testing.T) {
	hh := newHAHarness(t, false)
	addHADoors(t, hh)
	p, err := hh.gw.HomePrepare(entities.Command{Entity: haGate, Action: "unlock"})
	if err != nil || p.Tier != entities.TierLocked || p.Exempt {
		t.Fatalf("prepared %+v %v", p, err)
	}
	for _, caller := range []types.HomeCaller{{}, {Interactive: true}, {Approved: true}} {
		if r := hh.gw.HomeExecute(context.Background(), p.Prepared, caller); r.OK || r.Code != entities.CodeDenied {
			t.Errorf("%+v: %+v", caller, r)
		}
	}
	if _, err := hh.gw.HomePrepare(entities.Command{Entity: haAlley, Action: "unlock"}); entities.CodeOf(err) != entities.CodeNotControllable {
		t.Errorf("a door that is not allowed: %v", err)
	}
	if n := len(hh.caller.recorded()); n != 0 {
		t.Fatalf("%d calls", n)
	}
	if r := hh.gw.HomeExecute(context.Background(), p.Prepared, types.HomeCaller{Interactive: true, Approved: true}); !r.OK {
		t.Fatalf("approved in a live turn: %+v", r)
	}
	for _, cfg := range []entities.ControlConfig{
		{Tiers: &entities.TierLists{Direct: []string{"button"}}},
		{Entities: map[string]entities.EntityOverride{haGate: {Tier: entities.TierConfirm}}},
	} {
		if _, err := entities.NewPolicy(cfg); err == nil || !strings.Contains(err.Error(), "always locked") {
			t.Errorf("weakened: %v", err)
		}
	}
}

func TestDoorsAreNeverGranted(t *testing.T) {
	if !entities.NeverGrantable("button") {
		t.Fatal("a door can be granted")
	}
	g := &members.HomeGrants{Entities: []string{haGate}, MaxTier: "confirm"}
	if d := g.DecideFor(haGate, "", entities.TierLocked, true); d != members.DecisionNever {
		t.Fatalf("decision %v", d)
	}
}

// The picker has the door once: its sensor and the switch for every door
// are not in it.
func TestHouseDoorIsOneThing(t *testing.T) {
	hh := newHAHarness(t, false)
	addHADoors(t, hh)
	addHouse(t, hh.gw, true)
	c := houseClient(t, hh.entityHarness, "mac")
	list := func(query string) []string {
		hh.gw.handleHouseEntities(c, &protocol.HouseEntities{RequestID: "e", Query: query})
		return frameIDs(nextOfType(t, c, "house_entities_list"))
	}
	if got := list("side"); !reflect.DeepEqual(got, []string{haGate}) {
		t.Fatalf("picker %v", got)
	}
	if got := list("evacuation"); len(got) != 0 {
		t.Fatalf("picker has %v", got)
	}
	if f := placeIn(t, hh.gw, c, sampleRoom(t, hh.gw, "ground", "Hall", haGate)); f["ok"] != true {
		t.Fatalf("placed %v", f)
	}
	if got := list("side"); len(got) != 0 {
		t.Fatalf("placed, and still in the picker: %v", got)
	}
}

package ha

import (
	"reflect"
	"slices"
	"testing"

	"conduit/internal/entities"
)

// accessRegs is an invented UniFi Access system with one door, and a
// button of another integration that says it is one.
func accessRegs() ([]RegistryEntry, []Device) {
	const p = platformAccess
	return []RegistryEntry{
		{EntityID: "button.side_gate_unlock", UniqueID: "d1-unlock", Platform: p, DeviceID: "gate", OriginalName: "Unlock"},
		{EntityID: "binary_sensor.side_gate", UniqueID: "d1-access_door_dps", Platform: p, DeviceID: "gate"},
		{EntityID: "switch.unifi_access_evacuation", UniqueID: "hub-evacuation", Platform: p, DeviceID: "hub"},
		{EntityID: "switch.unifi_access_lockdown", UniqueID: "hub-lockdown", Platform: p, DeviceID: "hub"},
		{EntityID: "button.router_unlock", UniqueID: "r1-unlock", Platform: "other", DeviceID: "router"},
		{EntityID: "button.side_gate_restart", UniqueID: "d1-restart", Platform: p, DeviceID: "gate"},
		{EntityID: "switch.pump", UniqueID: "pump", Platform: "other", DeviceID: "pump"},
	}, []Device{{ID: "gate", Name: "Side gate"}, {ID: "hub", Name: "UniFi Access"},
		{ID: "router", Name: "Router"}, {ID: "pump", Name: "Pump"}}
}

func accessStates() []StateEvent {
	out := []StateEvent{st("binary_sensor.side_gate", "off", map[string]any{"device_class": "door", "friendly_name": "Side gate"}),
		st("button.unlisted_unlock", "unknown", nil)}
	for _, id := range []string{"button.side_gate_unlock", "button.router_unlock", "button.side_gate_restart"} {
		out = append(out, st(id, "unknown", map[string]any{"friendly_name": "Side gate Unlock"}))
	}
	for _, id := range []string{"switch.unifi_access_evacuation", "switch.unifi_access_lockdown", "switch.pump"} {
		out = append(out, st(id, "off", nil))
	}
	return out
}

const gate = "button.side_gate_unlock"

func accessSource(t *testing.T, allow ...string) (*Source, *entities.Registry, *fakeCaller) {
	t.Helper()
	s, reg, fc := newSource(t, nil)
	pol, err := entities.NewPolicy(entities.ControlConfig{Allow: allow})
	must(t, err)
	reg.SetPolicy(pol)
	e, d := accessRegs()
	must(t, setRegs(s, e, d, nil))
	must(t, s.SetStates(accessStates()))
	return s, reg, fc
}

func takenIDs(reg *entities.Registry) []string {
	var out []string
	for _, e := range reg.List(entities.Filter{}) {
		out = append(out, e.ID)
	}
	slices.Sort(out)
	return out
}

// Of all buttons only a door's unlock button is taken, and of the access
// system no switch: evacuation would open every door.
func TestDoorsAreTheOnlyButtons(t *testing.T) {
	s, reg, _ := accessSource(t, gate)
	want := []string{"binary_sensor.side_gate", gate, "switch.pump"}
	if got := takenIDs(reg); !reflect.DeepEqual(got, want) {
		t.Fatalf("taken %v, want %v", got, want)
	}
	if n := s.Stats().OtherKind; n != 5 {
		t.Errorf("other kind = %d", n)
	}
	e := get(t, reg, gate)
	if e.Name != "Side gate" || e.State != "closed" || !e.Available || !e.Controllable || e.Tier != entities.TierLocked ||
		!reflect.DeepEqual(e.Capabilities, []string{"unlock"}) || !entities.IsSecurity(e) {
		t.Errorf("door %+v", e)
	}
	if p := get(t, reg, "binary_sensor.side_gate").PartOf; p != gate {
		t.Errorf("sensor is part of %q", p)
	}
	// Without the registry nothing says that a button is a door.
	must(t, s.SetRegistries(Registries{EntriesIncomplete: true, Generation: s.RegistryGeneration()}))
	if _, ok := reg.Get(gate); ok {
		t.Error("a button without a registry entry is a door")
	}
}

// The door's state is its sensor's, and never "locked".
func TestDoorState(t *testing.T) {
	s, reg, _ := accessSource(t, gate)
	sensor := func(state string) {
		t.Helper()
		must(t, s.HandleState(st("binary_sensor.side_gate", state, map[string]any{"device_class": "door"})))
	}
	want := func(state string, available bool) {
		t.Helper()
		if e := get(t, reg, gate); e.State != state || e.Available != available {
			t.Fatalf("door %s (available %v), want %s (%v)", e.State, e.Available, state, available)
		}
	}
	sensor("on")
	want("open", true)
	sensor("unavailable")
	want("unknown", true)
	sensor("off")
	want("closed", true)
	// Pressed: Home Assistant's time of it says nothing about the door.
	must(t, s.HandleState(st(gate, "2026-01-01T10:00:00+00:00", nil)))
	want("closed", true)
	must(t, s.HandleState(st(gate, "unavailable", nil)))
	want("closed", false)
	must(t, s.HandleState(st(gate, "unknown", nil)))
	must(t, s.HandleState(StateEvent{EntityID: "binary_sensor.side_gate", Removed: true}))
	want("unknown", true)
	sensor("on")
	want("open", true)
	// A sensor the owner excluded, or HA disabled, is not told through the
	// door either.
	e, d := accessRegs()
	e[1].DisabledBy = "user"
	must(t, setRegs(s, e, d, nil))
	want("unknown", true)
	// The owner's own name for the button wins.
	e[0].Name = "Alley"
	must(t, setRegs(s, e, d, nil))
	if n := get(t, reg, gate).Name; n != "Alley" {
		t.Errorf("name %q", n)
	}
}

func TestDoorUnlockIsOnePress(t *testing.T) {
	s, reg, fc := accessSource(t, gate)
	e := get(t, reg, gate)
	must(t, s.Execute(ctxBG(), e, entities.Command{Entity: gate, Action: "unlock"}))
	if got := fc.recorded(); !reflect.DeepEqual(got, []recorded{{"button", "press", map[string]any{"entity_id": gate}}}) {
		t.Fatalf("calls %+v", got)
	}
	for _, c := range []entities.Command{{Action: "lock"}, {Action: "run"}, {Action: "turn_on"}, {Action: "open"},
		{Action: "unlock", Value: map[string]any{"for": 60.0}}} {
		c.Entity = gate
		if err := s.Execute(ctxBG(), e, c); err == nil {
			t.Errorf("%s was sent", c.Action)
		}
	}
	// The id moved to another door since: nothing is pressed.
	must(t, s.RegistryChanged(gate))
	if err := s.Execute(ctxBG(), e, entities.Command{Entity: gate, Action: "unlock"}); entities.CodeOf(err) != entities.CodeUnavailable {
		t.Errorf("while the registry changes: %v", err)
	}
	if len(fc.recorded()) != 1 {
		t.Fatalf("calls %+v", fc.recorded())
	}
}

func TestDoorNeedsTheAllowList(t *testing.T) {
	_, reg, _ := accessSource(t)
	if e := get(t, reg, gate); e.Controllable || e.Tier != entities.TierLocked {
		t.Fatalf("not allowed, but %+v", e)
	}
}

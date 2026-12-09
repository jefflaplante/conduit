package ha

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"conduit/internal/entities"
)

// Reviewer's case: two locks swap entity ids. The registry event marks
// both ids before their state events are applied; the command confirmed
// for device X (identity in the token) never reaches device Y.
func TestEntityIDSwapIsNotExecutable(t *testing.T) {
	s, reg, fc := newSource(t, nil)
	pol, err := entities.NewPolicy(entities.ControlConfig{Allow: []string{"lock.a", "lock.b"}})
	must(t, err)
	reg.SetPolicy(pol)
	must(t, setRegs(s, []RegistryEntry{
		{EntityID: "lock.a", Platform: "zwave_js", UniqueID: "X"},
		{EntityID: "lock.b", Platform: "zwave_js", UniqueID: "Y"},
	}, nil, nil))
	must(t, s.SetStates([]StateEvent{st("lock.a", "locked", map[string]any{"friendly_name": "Front door"}),
		st("lock.b", "locked", map[string]any{"friendly_name": "Back door"})}))
	confirmed := get(t, reg, "lock.a") // what the confirmation token was bound to
	if confirmed.Identity != "ha:zwave_js:X" || !confirmed.Controllable {
		t.Fatalf("before: %+v", confirmed)
	}
	// HA fires entity_registry_updated (entity_id, old_entity_id) for the
	// rename; the transport reports it at once.
	must(t, s.RegistryChanged("lock.a", "lock.b"))
	// The swap's state events, as the transport's coalescing queue hands
	// them over in one batch.
	must(t, s.HandleStates([]StateEvent{
		{EntityID: "lock.a", Removed: true},
		st("lock.a", "unlocked", map[string]any{"friendly_name": "Back door"}),
		st("lock.b", "locked", map[string]any{"friendly_name": "Front door"}),
	}))
	for _, id := range []string{"lock.a", "lock.b"} {
		if e := get(t, reg, id); e.Controllable {
			t.Errorf("%s controllable while the registry change is pending", id)
		}
	}
	err = s.Execute(context.Background(), confirmed, entities.Command{Entity: "lock.a", Action: "unlock"})
	if entities.CodeOf(err) != entities.CodeUnavailable || !strings.Contains(err.Error(), "pending") {
		t.Fatalf("Execute during the pending change: %v", err)
	}
	// A refresh fetched before the change does not clear it.
	must(t, s.SetRegistries(Registries{Entries: []RegistryEntry{{EntityID: "lock.a", Platform: "zwave_js", UniqueID: "X"}},
		Generation: s.RegistryGeneration() - 1}))
	if err := s.Execute(context.Background(), confirmed, entities.Command{Entity: "lock.a", Action: "unlock"}); entities.CodeOf(err) != entities.CodeUnavailable {
		t.Fatalf("Execute after a stale refresh: %v", err)
	}
	// The real refresh lands: lock.a is now device Y.
	must(t, setRegs(s, []RegistryEntry{
		{EntityID: "lock.a", Platform: "zwave_js", UniqueID: "Y"},
		{EntityID: "lock.b", Platform: "zwave_js", UniqueID: "X"},
	}, nil, nil))
	now := get(t, reg, "lock.a")
	if now.Identity != "ha:zwave_js:Y" || now.Name != "Back door" || !now.Controllable {
		t.Fatalf("after refresh: %+v", now)
	}
	err = s.Execute(context.Background(), confirmed, entities.Command{Entity: "lock.a", Action: "unlock"})
	if entities.CodeOf(err) != entities.CodeUnavailable || !strings.Contains(err.Error(), "different device") {
		t.Fatalf("stale token after refresh: %v", err)
	}
	if n := len(fc.recorded()); n != 0 {
		t.Fatalf("%d calls reached HA", n)
	}
	must(t, s.Execute(context.Background(), now, entities.Command{Entity: "lock.a", Action: "unlock"}))
}

func TestRegistryChangedAllAndNewEntities(t *testing.T) {
	s, reg, _ := newSource(t, nil)
	must(t, setRegs(s, []RegistryEntry{{EntityID: "switch.a", Platform: "p", UniqueID: "1"}}, nil, nil))
	must(t, s.SetStates([]StateEvent{st("switch.a", "on", nil), st("switch.yaml", "on", nil)}))
	must(t, s.RegistryChanged()) // a device or area registry change: everything
	for _, id := range []string{"switch.a", "switch.yaml"} {
		if get(t, reg, id).Controllable {
			t.Errorf("%s controllable", id)
		}
	}
	// A new id without an entry is not taken while a refresh is pending.
	must(t, s.HandleState(st("switch.new", "on", nil)))
	if _, ok := reg.Get("switch.new"); ok {
		t.Fatal("entity without a registry entry taken during a pending refresh")
	}
	if st := s.Stats(); st.Unresolved != 1 || !st.PendingAll {
		t.Errorf("stats %+v", st)
	}
	must(t, setRegs(s, []RegistryEntry{{EntityID: "switch.a", Platform: "p", UniqueID: "1"}}, nil, nil))
	if _, ok := reg.Get("switch.new"); !ok || !get(t, reg, "switch.a").Controllable || !get(t, reg, "switch.yaml").Controllable {
		t.Error("refresh did not restore control or take the new entity")
	}
}

// Reviewer's case: with max_entities 1 the registry was cut with the
// states, so a hidden switch lost its entry and was taken.
func TestRegistryNeverCutByMaxEntities(t *testing.T) {
	s, reg, _ := newSource(t, &Config{MaxEntities: 1})
	var entries []RegistryEntry
	var states []StateEvent
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("light.l%d", i)
		entries = append(entries, RegistryEntry{EntityID: id})
		states = append(states, st(id, "on", nil))
	}
	entries = append(entries, RegistryEntry{EntityID: "switch.hidden", HiddenBy: "user"})
	states = append(states, st("switch.hidden", "on", nil))
	must(t, setRegs(s, entries, nil, nil))
	must(t, s.SetStates(states))
	must(t, s.HandleState(StateEvent{EntityID: "light.l0", Removed: true}))
	for i := 1; i < 8; i++ {
		must(t, s.HandleState(StateEvent{EntityID: fmt.Sprintf("light.l%d", i), Removed: true}))
	}
	if _, ok := reg.Get("switch.hidden"); ok {
		t.Fatal("hidden switch taken")
	}
	if got := ids(reg); len(got) != 0 {
		t.Errorf("taken %v", got)
	}
}

func TestIncompleteRegistriesFailClosed(t *testing.T) {
	s, reg, _ := newSource(t, nil)
	must(t, s.SetRegistries(Registries{
		Entries: []RegistryEntry{{EntityID: "light.known", DeviceID: "d1"}, {EntityID: "light.lost_device", DeviceID: "gone"}},
		Devices: []Device{{ID: "d1", Name: "Bulb"}}, EntriesIncomplete: true, DevicesIncomplete: true,
	}))
	must(t, s.SetStates([]StateEvent{st("light.known", "on", nil), st("light.lost_device", "on", nil), st("light.no_entry", "on", nil)}))
	if got := ids(reg); !reflect.DeepEqual(got, []string{"light.known"}) {
		t.Fatalf("taken %v", got)
	}
	if st := s.Stats(); st.Unresolved != 2 {
		t.Errorf("stats %+v", st)
	}
	// Complete registries: entities without an entry, or whose device id
	// is simply unknown, are taken.
	must(t, s.SetRegistries(Registries{Entries: []RegistryEntry{{EntityID: "light.known", DeviceID: "d1"},
		{EntityID: "light.lost_device", DeviceID: "gone"}}, Devices: []Device{{ID: "d1"}}}))
	if got := ids(reg); len(got) != 3 {
		t.Errorf("taken %v", got)
	}
}

// Reviewer's case: an HA restart delivers most entities as events. 2,000
// new entities in batches must be fast, and batch and one-by-one delivery
// must end in the same registry state.
func TestBatchesAreCheap(t *testing.T) {
	mk := func(n int) []StateEvent {
		var out []StateEvent
		for i := 0; i < n; i++ {
			out = append(out, st(fmt.Sprintf("sensor.s%04d", i), fmt.Sprint(i), nil),
				st(fmt.Sprintf("switch.w%04d", i), "on", nil))
		}
		return out
	}
	evs := mk(1000) // 2,000 entities
	s, reg, _ := newSource(t, nil)
	must(t, s.SetStates(evs[:100]))
	// Deterministic: under the cap, new entities never trigger a full
	// re-selection, batched or one by one.
	before := s.reselections
	for i := 100; i < len(evs); i += 100 {
		must(t, s.HandleStates(evs[i:min(i+100, len(evs))]))
	}
	if n := s.reselections - before; n != 0 {
		t.Errorf("2,000 entities in batches: %d full re-selections, want 0", n)
	}
	s2, reg2, _ := newSource(t, nil)
	must(t, s2.SetStates(evs[:100]))
	before = s2.reselections
	for _, ev := range evs[100:] {
		must(t, s2.HandleState(ev))
	}
	if n := s2.reselections - before; n != 0 {
		t.Errorf("one by one: %d full re-selections, want 0", n)
	}
	if a, b := reg.List(entities.Filter{}), reg2.List(entities.Filter{}); !reflect.DeepEqual(a, b) || len(a) != DefaultMaxEntities {
		t.Errorf("batch and one-by-one differ (%d vs %d entities)", len(a), len(b))
	}
	// Over the cap: the selection still keeps switches before sensors.
	more := mk(1500)
	must(t, s.HandleStates(more[2000:]))
	must(t, s2.SetStates(append(evs, more[2000:]...)))
	if a, b := ids(reg), ids(reg2); !reflect.DeepEqual(a, b) {
		t.Error("over the cap, batch and full dump differ")
	}
	if _, ok := reg.Get("switch.w1499"); !ok {
		t.Error("a switch was cut before sensors")
	}
	// A state change of a taken entity rebuilds only that entity.
	before = s.reselections
	for i := 0; i < 1000; i++ {
		must(t, s.HandleState(st("switch.w0001", []string{"on", "off"}[i%2], nil)))
	}
	if n := s.reselections - before; n != 0 {
		t.Errorf("1,000 single changes: %d full re-selections, want 0", n)
	}
	must(t, s.HandleState(st("switch.w0001", "off", nil)))
	if e := get(t, reg, "switch.w0001"); e.State != "off" {
		t.Error("change lost")
	}
}

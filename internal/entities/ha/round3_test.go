package ha

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"conduit/internal/entities"
)

// Reviewer's sequence: with the socket down, a REST dump taken after a
// swap must not make the old identity commandable.
func TestRESTFallbackIsReadOnly(t *testing.T) {
	s, reg, fc := newSource(t, nil)
	pol, err := entities.NewPolicy(entities.ControlConfig{Allow: []string{"lock.a", "lock.b"}})
	must(t, err)
	reg.SetPolicy(pol)
	must(t, setRegs(s, []RegistryEntry{{EntityID: "lock.a", Platform: "p", UniqueID: "X"}, {EntityID: "lock.b", Platform: "p", UniqueID: "Y"}}, nil, nil))
	must(t, s.SetStates([]StateEvent{st("lock.a", "locked", nil), st("lock.b", "locked", nil)}))
	confirmed := get(t, reg, "lock.a")
	if !confirmed.Controllable {
		t.Fatal("not controllable while connected")
	}
	must(t, s.SetConnected(false))
	// The swap happens while the socket is down; the REST poll sees it.
	must(t, s.SetStates([]StateEvent{st("lock.a", "unlocked", nil), st("lock.b", "locked", nil)}))
	e := get(t, reg, "lock.a")
	if !e.Available || e.Controllable || e.State != "unlocked" {
		t.Fatalf("on REST: %+v", e)
	}
	if err := s.Execute(context.Background(), confirmed, entities.Command{Entity: "lock.a", Action: "unlock"}); entities.CodeOf(err) != entities.CodeUnavailable {
		t.Fatalf("Execute on REST: %v", err)
	}
	// Reconnect: connected and a dump are not enough; the registries are.
	gen := s.RegistryGeneration()
	must(t, s.SetConnected(true))
	must(t, s.SetStates([]StateEvent{st("lock.a", "unlocked", nil), st("lock.b", "locked", nil)}))
	if get(t, reg, "lock.a").Controllable {
		t.Fatal("controllable before the registries")
	}
	must(t, s.SetRegistries(Registries{Entries: []RegistryEntry{{EntityID: "lock.a", Platform: "p", UniqueID: "Y"},
		{EntityID: "lock.b", Platform: "p", UniqueID: "X"}}, Generation: gen}))
	if e := get(t, reg, "lock.a"); !e.Controllable || e.Identity != "ha:p:Y" {
		t.Fatalf("after reconnect: %+v", e)
	}
	if err := s.Execute(context.Background(), confirmed, entities.Command{Entity: "lock.a", Action: "unlock"}); entities.CodeOf(err) != entities.CodeUnavailable {
		t.Fatalf("old identity after reconnect: %v", err)
	}
	if n := len(fc.recorded()); n != 0 {
		t.Fatalf("%d calls sent", n)
	}
}

func TestDeviceChangeMarksOnlyItsEntities(t *testing.T) {
	s, reg, _ := newSource(t, nil)
	must(t, setRegs(s, []RegistryEntry{{EntityID: "light.a1", DeviceID: "A"}, {EntityID: "switch.a2", DeviceID: "A"},
		{EntityID: "light.b1", DeviceID: "B"}}, []Device{{ID: "A"}, {ID: "B"}}, nil))
	must(t, s.SetStates([]StateEvent{st("light.a1", "on", nil), st("switch.a2", "on", nil), st("light.b1", "on", nil)}))
	for i := 0; i < 50; i++ { // a device that updates its registry entry constantly
		must(t, s.DeviceChanged("A"))
		must(t, s.DeviceChanged(""))
	}
	if get(t, reg, "light.a1").Controllable || get(t, reg, "switch.a2").Controllable {
		t.Error("device A's entities still controllable")
	}
	if !get(t, reg, "light.b1").Controllable {
		t.Error("device B affected by device A's changes")
	}
	must(t, setRegs(s, []RegistryEntry{{EntityID: "light.a1", DeviceID: "A"}, {EntityID: "switch.a2", DeviceID: "A"},
		{EntityID: "light.b1", DeviceID: "B"}}, []Device{{ID: "A"}, {ID: "B"}}, nil))
	if !get(t, reg, "light.a1").Controllable {
		t.Error("refresh did not clear device A")
	}
}

func TestPendingStale(t *testing.T) {
	s, _, _ := newSource(t, nil)
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return clock }
	must(t, s.SetStates([]StateEvent{st("switch.a", "on", nil)}))
	must(t, s.RegistryChanged("switch.a"))
	if st := s.Stats(); st.PendingStale || !st.PendingSince.Equal(clock) {
		t.Fatalf("fresh mark: %+v", st)
	}
	clock = clock.Add(10 * time.Second)
	must(t, s.RegistryChanged("switch.a")) // a newer change keeps the oldest age
	clock = clock.Add(25 * time.Second)
	if st := s.Stats(); !st.PendingStale || !s.PendingSince().Equal(clock.Add(-35*time.Second)) {
		t.Errorf("35 s old mark: %+v", st)
	}
	must(t, setRegs(s, nil, nil, nil))
	if st := s.Stats(); st.PendingStale || !st.PendingSince.IsZero() {
		t.Errorf("after refresh: %+v", st)
	}
}

func TestRegistryNameWins(t *testing.T) {
	s, reg, _ := newSource(t, nil)
	must(t, setRegs(s, []RegistryEntry{{EntityID: "lock.front_door", Name: "Main entrance", OriginalName: "Lock", DeviceID: "d"}},
		[]Device{{ID: "d", Name: "Front door"}}, nil))
	must(t, s.SetStates([]StateEvent{st("lock.front_door", "locked", map[string]any{"friendly_name": "Customized name"})}))
	if n := get(t, reg, "lock.front_door").Name; n != "Main entrance" {
		t.Errorf("name %q", n)
	}
}

// Reviewer's case (400 events at the cap each re-selected): at the cap, new entities that sort after every taken
// one must not each trigger a full re-selection.
func TestOverCapAddsAreCheap(t *testing.T) {
	var base, extra []StateEvent
	for i := 0; i < 200; i++ {
		base = append(base, st(fmt.Sprintf("switch.a%03d", i), "on", nil))
	}
	for i := 0; i < 400; i++ {
		extra = append(extra, st(fmt.Sprintf("sensor.z%03d", i), "1", nil))
	}
	extra = append(extra, st("light.first", "on", nil)) // sorts before every switch: displaces one
	s, reg, _ := newSource(t, &Config{MaxEntities: 200})
	must(t, s.SetStates(base))
	before := s.reselections
	for _, ev := range extra {
		must(t, s.HandleState(ev))
	}
	// Only light.first (sorts before the last taken entity) re-selects.
	if n := s.reselections - before; n != 1 {
		t.Errorf("401 events at the cap: %d full re-selections, want 1", n)
	}
	s2, reg2, _ := newSource(t, &Config{MaxEntities: 200})
	must(t, s2.SetStates(append(append([]StateEvent(nil), base...), extra...)))
	if a, b := ids(reg), ids(reg2); !reflect.DeepEqual(a, b) {
		t.Errorf("incremental and full selection differ:\n%v\n%v", a, b)
	}
	if st := s.Stats(); st.OverLimit != 401 || st.Taken != 200 {
		t.Errorf("stats %+v", st)
	}
	// Removing a taken entity lets the next one in line in.
	must(t, s.HandleState(StateEvent{EntityID: "light.first", Removed: true}))
	must(t, s2.HandleState(StateEvent{EntityID: "light.first", Removed: true}))
	if a, b := ids(reg), ids(reg2); !reflect.DeepEqual(a, b) || len(a) != 200 {
		t.Errorf("after removal differ: %d vs %d", len(a), len(b))
	}
}

package entities

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func newTestRegistry(t *testing.T, opts RegistryOptions, sources ...Source) *Registry {
	t.Helper()
	r := NewRegistry(opts)
	for i, s := range sources {
		if err := r.Register(s, i); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func TestRegistryNotifiesOnlyRealChanges(t *testing.T) {
	clock := newClock()
	src := &fakeSource{name: "a"}
	r := newTestRegistry(t, RegistryOptions{Now: clock.Now}, src)
	var batches [][]Entity
	cancel := r.Subscribe(func(c []Entity) { batches = append(batches, c) })

	light := Entity{ID: "light.kitchen_ceiling", Name: "Kitchen ceiling", State: "on",
		Attributes: map[string]any{"brightness": 50}, Capabilities: []string{"on_off"}, Available: true, Controllable: true}
	must(t, r.Apply("a", []Entity{light}, nil))
	first := mustGet(t, r, light.ID).UpdatedAt
	clock.Add(time.Second)
	must(t, r.Apply("a", []Entity{light}, nil))         // identical
	must(t, r.Apply("a", nil, []string{"switch.none"})) // unknown remove
	if len(batches) != 1 {
		t.Fatalf("%d batches, want 1", len(batches))
	}
	if got := mustGet(t, r, light.ID).UpdatedAt; !got.Equal(first) {
		t.Error("UpdatedAt moved without a change")
	}
	for _, change := range []func(e *Entity){
		func(e *Entity) { e.State = "off" },
		func(e *Entity) { e.Attributes = map[string]any{"brightness": 51} },
		func(e *Entity) { e.Attributes = map[string]any{"brightness": 51, "link_quality": 9} },
		func(e *Entity) { e.Available = false },
		func(e *Entity) { e.Name = "Kitchen" },
	} {
		change(&light)
		clock.Add(time.Second)
		must(t, r.Apply("a", []Entity{light}, nil))
	}
	if len(batches) != 6 {
		t.Fatalf("%d batches, want 6", len(batches))
	}
	if e := mustGet(t, r, light.ID); !e.UpdatedAt.Equal(clock.Now()) || e.Tier != TierDirect {
		t.Errorf("UpdatedAt %v tier %s", e.UpdatedAt, e.Tier)
	}
	// Subscribers get copies: mutating one does not touch the registry.
	batches[5][0].Attributes["brightness"] = 99.0
	if mustGet(t, r, light.ID).Attributes["brightness"] != 51.0 {
		t.Error("subscriber shares the registry's map")
	}
	must(t, r.Apply("a", nil, []string{light.ID}))
	if last := batches[len(batches)-1]; len(last) != 1 || last[0].State != StateUnknown || last[0].Available {
		t.Errorf("removal notified as %+v", last)
	}
	cancel()
	cancel()
	must(t, r.Apply("a", []Entity{light}, nil))
	if len(batches) != 7 {
		t.Error("cancelled subscriber still called")
	}
}

func TestRegistrySourcePriority(t *testing.T) {
	low, high := &fakeSource{name: "z2m"}, &fakeSource{name: "ha"}
	r := NewRegistry(RegistryOptions{})
	must(t, r.Register(low, 1))
	must(t, r.Register(high, 5))
	base := Entity{ID: "switch.desk_lamp", Available: true, Controllable: true, Capabilities: []string{CapOnOff}}
	a, b := base, base
	a.Name, b.Name = "from z2m", "from ha"
	must(t, r.Apply("z2m", []Entity{a}, nil))
	must(t, r.Apply("ha", []Entity{b}, nil))
	e, src, _ := r.commandTarget(base.ID)
	if e.Name != "from ha" || src != high {
		t.Errorf("high priority not used: %s", e.Name)
	}
	must(t, r.Apply("ha", nil, []string{base.ID}))
	e, src, _ = r.commandTarget(base.ID)
	if e.Name != "from z2m" || src != low {
		t.Errorf("fallback not used: %s", e.Name)
	}
	if err := r.Apply("nobody", []Entity{a}, nil); err == nil {
		t.Error("unregistered source accepted")
	}
	if err := r.Register(&fakeSource{name: "ha"}, 0); err == nil {
		t.Error("duplicate source accepted")
	}
	if err := r.Register(&fakeSource{}, 0); err == nil {
		t.Error("unnamed source accepted")
	}
}

func TestRegistryBoundsAndSnapshot(t *testing.T) {
	r := newTestRegistry(t, RegistryOptions{MaxEntities: 2}, &fakeSource{name: "a"})
	err := r.Apply("a", []Entity{
		{ID: "switch.a", State: "on"}, {ID: "Bad.id"}, {ID: "switch.b"}, {ID: "switch.c"},
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "1 entities with invalid ids and 1 over the limit") {
		t.Errorf("err %v", err)
	}
	if got := ids(r.List(Filter{})); !reflect.DeepEqual(got, []string{"switch.a", "switch.b"}) {
		t.Errorf("stored %v", got)
	}
	// Updates to known ids still work when full.
	must(t, r.Apply("a", []Entity{{ID: "switch.b", State: "off"}}, nil))
	snap := r.Snapshot([]string{"switch.b", "lock.front_door", "NOT VALID", "switch.b", "switch.a"})
	if got := ids(snap); !reflect.DeepEqual(got, []string{"switch.b", "lock.front_door", "switch.a"}) {
		t.Fatalf("snapshot %v", got)
	}
	if snap[0].State != "off" || snap[1].Domain != "lock" || snap[1].State != StateUnknown || snap[1].Available || snap[1].Tier != TierDirect {
		t.Errorf("snapshot %+v", snap)
	}
}

func TestRegistryListFilter(t *testing.T) {
	r := newTestRegistry(t, RegistryOptions{}, &fakeSource{name: "a"})
	must(t, r.Apply("a", []Entity{
		{ID: "switch.b", Area: "Hall", Controllable: true, Capabilities: []string{CapOnOff}},
		{ID: "switch.a", Area: "Kitchen"},
		{ID: "sensor.t", Area: "Hall", Controllable: true}, // sensors never controllable
	}, nil))
	if got := ids(r.List(Filter{Domain: "switch"})); !reflect.DeepEqual(got, []string{"switch.a", "switch.b"}) {
		t.Errorf("domain %v", got)
	}
	if got := ids(r.List(Filter{Area: "Hall", ControllableOnly: true})); !reflect.DeepEqual(got, []string{"switch.b"}) {
		t.Errorf("area+controllable %v", got)
	}
}

func TestRegistrySetPolicy(t *testing.T) {
	r := newTestRegistry(t, RegistryOptions{}, &fakeSource{name: "a"})
	must(t, r.Apply("a", []Entity{
		{ID: "lock.front_door", Controllable: true, Capabilities: []string{CapLock}},
		{ID: "light.kitchen_ceiling", Controllable: true, Capabilities: []string{CapOnOff}},
	}, nil))
	if mustGet(t, r, "lock.front_door").Controllable {
		t.Fatal("lock controllable without allow")
	}
	var got []string
	r.Subscribe(func(c []Entity) { got = append(got, ids(c)...) })
	p, err := NewPolicy(ControlConfig{Allow: []string{"lock.front_door"}})
	must(t, err)
	r.SetPolicy(p)
	if !mustGet(t, r, "lock.front_door").Controllable || !reflect.DeepEqual(got, []string{"lock.front_door"}) {
		t.Errorf("after allow: notified %v", got)
	}
	r.SetPolicy(nil)
	if mustGet(t, r, "lock.front_door").Controllable {
		t.Error("nil policy is not the default")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

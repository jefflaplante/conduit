package entities

import (
	"fmt"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newTestRegistry(t *testing.T, opts RegistryOptions, sources ...Source) *Registry {
	t.Helper()
	r := newReg(t, opts)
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
	rec := recordBatches(t, r)
	apply := func(up []Entity, rm []string) int {
		t.Helper()
		must(t, r.Apply("a", up, rm))
		return len(rec.all()) // waits for delivery, so nothing coalesces
	}

	light := Entity{ID: "light.kitchen_ceiling", Name: "Kitchen ceiling", State: "on",
		Attributes: map[string]any{"brightness": 50, "hvac_modes": []any{"heat", "off"}}, Capabilities: []string{"on_off"}, Available: true, Controllable: true}
	apply([]Entity{light}, nil)
	first := mustGet(t, r, light.ID).UpdatedAt
	clock.Add(time.Second)
	apply([]Entity{light}, nil) // identical (list attribute included)
	if n := apply(nil, []string{"switch.none"}); n != 1 {
		t.Fatalf("%d batches, want 1", n)
	}
	if got := mustGet(t, r, light.ID).UpdatedAt; !got.Equal(first) {
		t.Error("UpdatedAt moved without a change")
	}
	for _, change := range []func(e *Entity){
		func(e *Entity) { e.State = "off" },
		func(e *Entity) { e.Attributes = map[string]any{"brightness": 51} },
		func(e *Entity) { e.Attributes = map[string]any{"brightness": 51, "link_quality": 9} },
		func(e *Entity) {
			e.Attributes = map[string]any{"brightness": 51, "link_quality": 9, "hvac_modes": []string{"heat"}}
		},
		func(e *Entity) { e.Available = false },
		func(e *Entity) { e.Name = "Kitchen" },
		func(e *Entity) { e.Identity = "zigbee:0x2" },
	} {
		change(&light)
		clock.Add(time.Second)
		apply([]Entity{light}, nil)
	}
	batches := rec.all()
	if len(batches) != 8 {
		t.Fatalf("%d batches, want 8", len(batches))
	}
	if e := mustGet(t, r, light.ID); !e.UpdatedAt.Equal(clock.Now()) || e.Tier != TierDirect {
		t.Errorf("UpdatedAt %v tier %s", e.UpdatedAt, e.Tier)
	}
	// Subscribers get copies: mutating one does not touch the registry.
	batches[7][0].Attributes["brightness"] = 99.0
	batches[7][0].Attributes["hvac_modes"].([]string)[0] = "x"
	if e := mustGet(t, r, light.ID); e.Attributes["brightness"] != 51.0 || e.Attributes["hvac_modes"].([]string)[0] != "heat" {
		t.Error("subscriber shares the registry's attributes")
	}
	apply(nil, []string{light.ID})
	batches = rec.all()
	if last := batches[len(batches)-1]; len(last) != 1 || last[0].State != StateUnknown || last[0].Available {
		t.Errorf("removal notified as %+v", last)
	}
}

func TestRegistryCoalescesAndOrders(t *testing.T) {
	r := newTestRegistry(t, RegistryOptions{}, &fakeSource{name: "a"})
	block := make(chan struct{})
	var mu sync.Mutex
	var seen []string
	cancel := r.Subscribe(func(c Change) {
		<-block // hold the dispatcher so changes pile up
		mu.Lock()
		for _, e := range c.Entities {
			seen = append(seen, e.ID+"="+e.State)
		}
		mu.Unlock()
	})
	defer cancel()
	must(t, r.Apply("a", []Entity{{ID: "switch.a", State: "0"}}, nil))
	time.Sleep(10 * time.Millisecond) // let the dispatcher pick up the first batch and block
	for i := 1; i <= 100; i++ {
		must(t, r.Apply("a", []Entity{{ID: "switch.a", State: fmt.Sprint(i)}, {ID: "switch.b", State: fmt.Sprint(i)}}, nil))
	}
	r.disp.mu.Lock()
	pending := len(r.disp.pending)
	r.disp.mu.Unlock()
	if pending > 2 {
		t.Errorf("pending set holds %d entries for 2 entities", pending)
	}
	close(block)
	r.disp.flush()
	mu.Lock()
	defer mu.Unlock()
	last := map[string]int{}
	for _, s := range seen {
		id, v, _ := strings.Cut(s, "=")
		n, _ := strconv.Atoi(v)
		if n < last[id] {
			t.Fatalf("older state after newer: %v", seen)
		}
		last[id] = n
	}
	if last["switch.a"] != 100 || last["switch.b"] != 100 || len(seen) > 4 {
		t.Errorf("deliveries %v", seen)
	}
}

func TestRegistrySubscriberMayCallBackAndPanic(t *testing.T) {
	var panics atomic.Int64
	r := newTestRegistry(t, RegistryOptions{OnSubscriberPanic: func(any) { panics.Add(1) }}, &fakeSource{name: "a"})
	r.Subscribe(func(Change) { panic("boom") })
	r.Subscribe(func(c Change) {
		// Calling back into the registry from a subscriber must not deadlock.
		if c.Entities[0].ID == "switch.a" {
			must(t, r.Apply("a", []Entity{{ID: "switch.echo"}}, nil))
			r.SetPolicy(nil)
		}
	})
	rec := recordBatches(t, r)
	must(t, r.Apply("a", []Entity{{ID: "switch.a"}}, nil))
	r.disp.flush()
	if got := ids(flatten(rec.all())); !reflect.DeepEqual(got, []string{"switch.a", "switch.echo"}) {
		t.Errorf("delivered %v", got)
	}
	if panics.Load() != 2 {
		t.Errorf("%d panics reported", panics.Load())
	}
}

func TestRegistryCloseStopsDispatcher(t *testing.T) {
	before := runtime.NumGoroutine()
	for i := 0; i < 20; i++ {
		r := NewRegistry(RegistryOptions{})
		must(t, r.Register(&fakeSource{name: "a"}, 0))
		r.Subscribe(func(Change) {})
		must(t, r.Apply("a", []Entity{{ID: "switch.a"}}, nil))
		r.Close()
		r.Close()
		must(t, r.Apply("a", []Entity{{ID: "switch.b"}}, nil)) // still usable, nothing delivered
		r.disp.flush()                                         // returns at once when closed
	}
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before {
		t.Errorf("goroutines: %d before, %d after", before, n)
	}
}

func flatten(bs [][]Entity) []Entity {
	var out []Entity
	for _, b := range bs {
		out = append(out, b...)
	}
	return out
}

func TestRegistrySourcePriority(t *testing.T) {
	low, high := &fakeSource{name: "z2m"}, &fakeSource{name: "ha"}
	r := newReg(t, RegistryOptions{})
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
	rec := recordBatches(t, r)
	p, err := NewPolicy(ControlConfig{Allow: []string{"lock.front_door"}})
	must(t, err)
	r.SetPolicy(p)
	if got := ids(flatten(rec.all())); !mustGet(t, r, "lock.front_door").Controllable || !reflect.DeepEqual(got, []string{"lock.front_door"}) {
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

func TestRegistryCloseFromSubscriber(t *testing.T) {
	before := runtime.NumGoroutine()
	r := NewRegistry(RegistryOptions{})
	must(t, r.Register(&fakeSource{name: "a"}, 0))
	returned := make(chan struct{})
	r.Subscribe(func(Change) {
		r.Close() // never waits, so it cannot wait for itself
		close(returned)
	})
	must(t, r.Apply("a", []Entity{{ID: "switch.a"}}, nil))
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("Close from a subscriber blocked")
	}
	select {
	case <-r.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("dispatcher did not stop")
	}
	r.Close() // second Close from outside returns at once
	waitGoroutines(t, before)
}

func TestRegistryCloseDoesNotWaitButDoneDoes(t *testing.T) {
	before := runtime.NumGoroutine()
	r := NewRegistry(RegistryOptions{})
	must(t, r.Register(&fakeSource{name: "a"}, 0))
	entered, release := make(chan struct{}), make(chan struct{})
	var finished atomic.Bool
	r.Subscribe(func(Change) {
		close(entered)
		<-release
		finished.Store(true)
	})
	must(t, r.Apply("a", []Entity{{ID: "switch.a"}}, nil))
	<-entered
	closed := make(chan struct{})
	go func() { r.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waited for the delivery in progress")
	}
	select {
	case <-r.Done():
		t.Fatal("Done closed while a delivery was in progress")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	<-r.Done()
	if !finished.Load() {
		t.Error("Done closed before the delivery returned")
	}
	// After Close: Apply works, Subscribe is a no-op, nothing is delivered.
	called := atomic.Bool{}
	cancel := r.Subscribe(func(Change) { called.Store(true) })
	cancel()
	must(t, r.Apply("a", []Entity{{ID: "switch.b"}}, nil))
	r.Close()
	time.Sleep(20 * time.Millisecond)
	if called.Load() {
		t.Error("subscriber added after Close was called")
	}
	if _, ok := r.Get("switch.b"); !ok {
		t.Error("Apply after Close lost the entity")
	}
	waitGoroutines(t, before)
}

func waitGoroutines(t *testing.T, before int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before {
		t.Errorf("goroutines: %d before, %d after", before, n)
	}
}

func TestRegistryPendingBoundAndResync(t *testing.T) {
	const max = 50
	r := newTestRegistry(t, RegistryOptions{MaxEntities: max}, &fakeSource{name: "a"})
	block := make(chan struct{})
	var mu sync.Mutex
	var got []Change
	r.Subscribe(func(c Change) {
		<-block
		mu.Lock()
		got = append(got, c)
		mu.Unlock()
	})
	must(t, r.Apply("a", []Entity{{ID: "switch.first"}}, nil))
	time.Sleep(10 * time.Millisecond) // the dispatcher is now blocked in the subscriber
	peak := 0
	for i := 0; i < 400; i++ { // rename churn: add a new id, remove the previous one
		var rm []string
		if i > 0 {
			rm = []string{fmt.Sprintf("switch.dev_%d", i-1)}
		}
		must(t, r.Apply("a", []Entity{{ID: fmt.Sprintf("switch.dev_%d", i), State: "on"}}, rm))
		r.disp.mu.Lock()
		if n := len(r.disp.pending); n > peak {
			peak = n
		}
		r.disp.mu.Unlock()
	}
	if peak > 2*max {
		t.Errorf("pending set reached %d entries (bound %d)", peak, 2*max)
	}
	close(block)
	r.disp.flush()
	mu.Lock()
	defer mu.Unlock()
	var resyncs []Change
	for _, c := range got {
		if c.Resync {
			resyncs = append(resyncs, c)
		}
	}
	if len(resyncs) != 1 {
		t.Fatalf("%d resyncs in %d deliveries", len(resyncs), len(got))
	}
	if g, w := ids(resyncs[0].Entities), ids(r.List(Filter{})); !reflect.DeepEqual(g, w) {
		t.Errorf("resync %v, List %v", g, w)
	}
	if !got[len(got)-1].Resync {
		t.Error("deltas after the resync, though nothing changed after it")
	}
}

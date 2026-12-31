package haclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"conduit/internal/entities"
	"conduit/internal/entities/ha"

	"github.com/gorilla/websocket"
)

// start runs c until the test ends and returns Run's result channel.
func start(t *testing.T, c *Client, sink Sink) (context.CancelFunc, chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx, sink) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("Run did not return after cancel")
		}
	})
	return cancel, done
}

func TestAuthInvalid(t *testing.T) {
	f := newFakeHA(t)
	f.token = "another-token"
	logs := &syncBuffer{}
	c := newTestClient(t, f, logs)
	_, done := start(t, c, &recSink{})
	select {
	case err := <-done:
		if !errors.Is(err, ErrAuthInvalid) {
			t.Fatalf("Run = %v", err)
		}
		done <- err // for the cleanup
	case <-time.After(10 * time.Second):
		t.Fatal("Run kept retrying after auth_invalid")
	}
	if h := c.Health(); !h.AuthInvalid || h.Connected {
		t.Errorf("health %+v", h)
	}
	if strings.Contains(logs.String(), testToken) {
		t.Error("token in logs")
	}
}

func TestInitialSyncOrder(t *testing.T) {
	f := newFakeHA(t)
	sink := &recSink{}
	c := newTestClient(t, f, &syncBuffer{})
	start(t, c, sink)
	waitFor(t, "first sync", func() bool { return len(sink.snapshot().dumps) == 1 })
	want := []string{"get_config", "subscribe_events", "subscribe_events", "subscribe_events", "subscribe_events",
		"config/area_registry/list", "config/device_registry/list", "config/entity_registry/list", "get_states"}
	if got := f.messages(0); !reflect.DeepEqual(got, want) {
		t.Fatalf("commands %v\nwant     %v", got, want)
	}
	s := sink.snapshot()
	if want := []string{"connected", "unit", "registries", "states"}; !reflect.DeepEqual(s.log, want) {
		t.Errorf("sink calls %v, want %v", s.log, want)
	}
	if s.unit != "°F" || len(s.dumps[0]) != 2 || s.dumps[0][0].EntityID != "light.kitchen_ceiling" {
		t.Errorf("sync content: unit %q dump %+v", s.unit, s.dumps[0])
	}
	// Elements of the wrong shape are skipped, nulls are empty strings.
	if len(s.areas) != 1 || len(s.entries) != 2 || s.entries[0].UniqueID != "u-light" || s.entries[0].DeviceID != "" || s.entries[0].Platform != "hue" {
		t.Errorf("registries: %+v %+v", s.areas, s.entries)
	}
	if d := s.devices[0]; d.Name != "Ceiling bulb" || !reflect.DeepEqual(d.Identifiers, [][2]string{{"hue", "x"}, {"mqtt", "zigbee2mqtt_0x00158d0001aaaaaa"}}) {
		t.Errorf("device %+v", d)
	}
	if h := c.Health(); !h.Connected || h.Via != "websocket" || h.Dropped != (Dropped{Areas: 1}) || s.incomplete {
		t.Errorf("health %+v incomplete=%v", h, s.incomplete)
	}
}

func TestStateChangeAndRemoval(t *testing.T) {
	f := newFakeHA(t)
	sink := &recSink{}
	c := newTestClient(t, f, &syncBuffer{})
	start(t, c, sink)
	waitFor(t, "sync", func() bool { return len(sink.snapshot().dumps) == 1 })
	f.push(map[string]any{"event_type": "state_changed", "data": map[string]any{"entity_id": "switch.desk_lamp",
		"old_state": map[string]any{"entity_id": "switch.desk_lamp", "state": "off"},
		"new_state": map[string]any{"entity_id": "switch.desk_lamp", "state": "on", "attributes": map[string]any{"friendly_name": "Desk"},
			"last_changed": "2026-01-01T10:00:00.5+00:00"}}})
	f.push(map[string]any{"event_type": "state_changed", "data": map[string]any{"entity_id": "light.kitchen_ceiling", "new_state": nil}})
	waitFor(t, "events", func() bool { return len(sink.snapshot().events) == 2 })
	ev := sink.snapshot().events
	if ev[0].EntityID != "switch.desk_lamp" || ev[0].State != "on" || ev[0].Removed || ev[0].Attributes["friendly_name"] != "Desk" || ev[0].LastChanged.IsZero() {
		t.Errorf("change: %+v", ev[0])
	}
	if ev[1].EntityID != "light.kitchen_ceiling" || !ev[1].Removed {
		t.Errorf("removal: %+v", ev[1])
	}
}

func TestRegistryRefreshDebounced(t *testing.T) {
	f := newFakeHA(t)
	sink := &recSink{}
	c := newTestClient(t, f, &syncBuffer{})
	start(t, c, sink)
	waitFor(t, "sync", func() bool { return len(sink.snapshot().dumps) == 1 })
	f.push(map[string]any{"event_type": "entity_registry_updated", "data": map[string]any{"action": "update",
		"entity_id": "lock.b", "old_entity_id": "lock.a", "changes": map[string]any{"entity_id": "lock.a"}}})
	waitFor(t, "immediate registry change", func() bool { return len(sink.snapshot().changed) == 1 })
	if got := sink.snapshot().changed[0]; !reflect.DeepEqual(got, []string{"lock.b", "lock.a"}) || sink.snapshot().regs != 1 {
		t.Errorf("RegistryChanged(%v) before refresh? regs=%d", got, sink.snapshot().regs)
	}
	for i := 0; i < 5; i++ {
		f.push(map[string]any{"event_type": "entity_registry_updated", "data": map[string]any{"action": "update"}})
		f.push(map[string]any{"event_type": "area_registry_updated", "data": map[string]any{"action": "update", "area_id": "kitchen"}})
		f.push(map[string]any{"event_type": "device_registry_updated", "data": map[string]any{"action": "update", "device_id": "d1"}})
		f.push(map[string]any{"event_type": "device_registry_updated", "data": map[string]any{"action": "update"}})
	}
	waitFor(t, "all registry changes", func() bool { s := sink.snapshot(); return len(s.changed) == 6 && len(s.devChanged) == 10 })
	snap := sink.snapshot()
	if got := snap.changed[5]; len(got) != 0 {
		t.Errorf("entity event without ids named %v", got)
	}
	if snap.devChanged[0] != "d1" || snap.devChanged[1] != "" {
		t.Errorf("device changes %v", snap.devChanged)
	}
	waitFor(t, "refresh", func() bool { return sink.snapshot().regs == 2 })
	time.Sleep(3 * testTiming.registryMinGap)
	if n := sink.snapshot().regs; n != 2 {
		t.Errorf("%d registry deliveries for one burst, want 2 (sync + one refresh)", n)
	}
	n := 0
	for _, m := range f.messages(0) {
		if m == "config/entity_registry/list" {
			n++
		}
	}
	if n != 2 {
		t.Errorf("entity registry fetched %d times", n)
	}
}

func TestReconnectAndResync(t *testing.T) {
	f := newFakeHA(t)
	sink := &recSink{}
	c := newTestClient(t, f, &syncBuffer{})
	start(t, c, sink)
	waitFor(t, "sync", func() bool { return len(sink.snapshot().dumps) == 1 })
	f.drop()
	waitFor(t, "resync on a new connection", func() bool {
		s := sink.snapshot()
		return f.connCount() == 2 && c.Health().Connected && s.log[len(s.log)-1] == "states"
	})
	if got := f.messages(1); len(got) != 9 || got[len(got)-1] != "get_states" {
		t.Errorf("second connection commands %v", got)
	}
	// The REST fallback may deliver a dump in between; the order around
	// the reconnect is always disconnected, then a full sync.
	log := strings.Join(sink.snapshot().log, ",")
	if !strings.Contains(log, "states,disconnected") || !strings.HasSuffix(log, "connected,unit,registries,states") {
		t.Errorf("sink calls %v", log)
	}
	if c.Health().Reconnects < 1 {
		t.Error("reconnect not counted")
	}
}

func TestOversizedMessage(t *testing.T) {
	f := newFakeHA(t)
	f.oversize = true
	sink := &recSink{}
	c := newTestClient(t, f, &syncBuffer{})
	start(t, c, sink)
	waitFor(t, "a retry", func() bool { return f.connCount() >= 2 })
	if h := c.Health(); !strings.Contains(h.LastError, "larger than") {
		t.Errorf("last error %q", h.LastError)
	}
	// The REST fallback may deliver its own dump while the socket keeps
	// failing, so the dumps are not counted: a socket sync is what the
	// sink logs as "connected".
	synced := func() bool {
		for _, x := range sink.snapshot().log {
			if x == "connected" {
				return true
			}
		}
		return false
	}
	if synced() {
		t.Error("oversized dump delivered")
	}
	f.mu.Lock()
	f.oversize = false
	f.mu.Unlock()
	waitFor(t, "recovery", func() bool { return synced() && c.Health().Connected && len(sink.snapshot().dumps) >= 1 })
}

func TestRESTFallbackWhileSocketDown(t *testing.T) {
	f := newFakeHA(t)
	f.wsDown = true
	sink := &recSink{}
	c := newTestClient(t, f, &syncBuffer{})
	start(t, c, sink)
	waitFor(t, "a poll", func() bool { return len(sink.snapshot().dumps) >= 1 })
	if h := c.Health(); h.Via != "rest" || h.Connected {
		t.Errorf("health during fallback %+v", h)
	}
	if d := sink.snapshot().dumps[0]; len(d) != 2 || d[1].EntityID != "switch.desk_lamp" {
		t.Errorf("polled dump %+v", d)
	}
	f.mu.Lock()
	f.wsDown = false
	f.mu.Unlock()
	waitFor(t, "socket", func() bool { return c.Health().Connected })
	time.Sleep(2 * testTiming.pollInterval) // a poll started before the socket came up may still finish
	f.mu.Lock()
	gets := f.statesGets
	f.mu.Unlock()
	time.Sleep(5 * testTiming.pollInterval)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.statesGets != gets {
		t.Errorf("still polling with the socket up: %d -> %d", gets, f.statesGets)
	}
}

func TestServiceCallOverWebSocket(t *testing.T) {
	f := newFakeHA(t)
	var gotData map[string]any
	f.onCall = func(domain, service string, data map[string]any) (bool, map[string]any) {
		gotData = data
		switch service {
		case "turn_on":
			return true, nil
		case "alarm_disarm":
			return false, map[string]any{"code": "service_validation_error", "message": "Validation error: Invalid alarm code provided",
				"translation_key": "invalid_code", "translation_domain": "manual"}
		case "alarm_arm_away":
			return false, map[string]any{"code": "service_validation_error", "message": "Arming requires a code but none was given for alarm_control_panel.house"}
		case "alarm_arm_home":
			return false, map[string]any{"code": "service_validation_error", "message": "Arming requires a code but none was given for alarm_control_panel.house",
				"translation_key": "code_arm_required", "translation_domain": "alarm_control_panel"}
		case "alarm_arm_night":
			return false, map[string]any{"code": "service_validation_error", "message": "Invalid code"} // no key: not trusted
		case "unlock":
			return false, map[string]any{"code": "unauthorized", "message": "Unauthorized"}
		case "slow_light", "slow_lock":
			time.Sleep(300 * time.Millisecond) // the fake answers in order: keep these last
			return true, nil
		case "lock":
			return false, map[string]any{"code": "not_found", "message": "Service lock.lock not found."}
		}
		return false, map[string]any{"code": "home_assistant_error", "message": "boom"}
	}
	logs := &syncBuffer{}
	sink := &recSink{}
	c := newTestClient(t, f, logs)
	start(t, c, sink)
	waitFor(t, "socket", func() bool { return c.Health().Connected })
	ctx := context.Background()
	if err := c.CallService(ctx, "light", "turn_on", map[string]any{"entity_id": "light.kitchen_ceiling", "brightness_pct": 40}); err != nil {
		t.Fatalf("turn_on: %v", err)
	}
	if gotData["brightness_pct"] != 40.0 {
		t.Errorf("service_data %v", gotData)
	}
	for service, kind := range map[string]ha.ErrorKind{"alarm_disarm": ha.KindWrongCode, "alarm_arm_away": ha.KindFailed,
		"alarm_arm_home": ha.KindCodeRequired, "alarm_arm_night": ha.KindFailed,
		"unlock": ha.KindUnauthorized, "lock": ha.KindNotFound, "open_cover": ha.KindFailed} {
		err := c.CallService(ctx, "x", service, map[string]any{"entity_id": "x.y", "code": "4321"})
		var ce *ha.CallError
		if !errors.As(err, &ce) || ce.Kind != kind {
			t.Errorf("%s: %v, want %s", service, err, kind)
		} else if strings.Contains(err.Error(), "4321") || strings.Contains(err.Error(), "Validation") {
			t.Errorf("%s: HA text in error: %v", service, err)
		}
	}
	// Timeouts: 5 s class (shortened here) for a light, 20 s class for a
	// lock, within the caller's ctx.
	var ce *ha.CallError
	if err := c.CallService(ctx, "light", "slow_light", nil); !errors.As(err, &ce) || ce.Kind != ha.KindTimeout {
		t.Errorf("light past its timeout: %v", err)
	}
	time.Sleep(400 * time.Millisecond)
	if err := c.CallService(ctx, "lock", "slow_lock", nil); err != nil {
		t.Errorf("lock within its longer timeout: %v", err)
	}
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := c.CallService(short, "lock", "slow_lock", nil); !errors.As(err, &ce) || ce.Kind != ha.KindTimeout {
		t.Errorf("caller's shorter ctx not honoured: %v", err)
	}
	// A scene gets its own class (shortened here; 9 s by default): longer
	// than a light's.
	time.Sleep(400 * time.Millisecond)
	if err := c.CallService(ctx, "scene", "slow_light", nil); err != nil {
		t.Errorf("scene within its timeout: %v", err)
	}
	f.mu.Lock()
	rest := len(f.restCalls)
	f.mu.Unlock()
	if rest != 0 {
		t.Errorf("%d calls went over REST with the socket up", rest)
	}
	if l := logs.String(); strings.Contains(l, "4321") || strings.Contains(l, testToken) {
		t.Errorf("secret in logs:\n%s", l)
	}
}

// Through the real source: a command from the commander reaches HA over
// the socket and a state event reaches the registry.
func TestEndToEndWithSource(t *testing.T) {
	f := newFakeHA(t)
	called := make(chan map[string]any, 1)
	f.onCall = func(_, _ string, data map[string]any) (bool, map[string]any) { called <- data; return true, nil }
	reg := entities.NewRegistry(entities.RegistryOptions{})
	defer reg.Close()
	c := newTestClient(t, f, &syncBuffer{})
	src, err := ha.New(ha.Config{}, reg, c)
	if err != nil {
		t.Fatal(err)
	}
	start(t, c, src)
	waitFor(t, "entity", func() bool { e, ok := reg.Get("switch.desk_lamp"); return ok && e.Available })
	cmd := entities.NewCommander(reg, entities.CommanderOptions{})
	lamp, _ := reg.Get("switch.desk_lamp")
	agent := entities.Request{Origin: entities.OriginAgent, Identity: lamp.Identity, Command: entities.Command{Entity: "switch.desk_lamp", Action: "turn_on"}}
	res := cmd.Do(context.Background(), agent)
	if !res.OK {
		t.Fatalf("command: %+v", res)
	}
	if d := <-called; d["entity_id"] != "switch.desk_lamp" {
		t.Errorf("data %v", d)
	}
	if e, _ := reg.Get("light.kitchen_ceiling"); e.Name != "Ceiling" || e.Area != "Kitchen" || e.Identity != "ha:hue:u-light" {
		t.Errorf("light %+v", e)
	}
	// A registry change makes the entity uncommandable at once, until the
	// debounced refresh lands.
	f.push(map[string]any{"event_type": "entity_registry_updated", "data": map[string]any{"action": "update", "entity_id": "switch.desk_lamp"}})
	waitFor(t, "pending", func() bool { e, _ := reg.Get("switch.desk_lamp"); return !e.Controllable })
	res = cmd.Do(context.Background(), agent)
	if res.OK || res.Code != entities.CodeNotControllable {
		t.Fatal("command accepted during a pending registry change")
	}
	waitFor(t, "refresh", func() bool { e, _ := reg.Get("switch.desk_lamp"); return e.Controllable })
	f.drop()
	waitFor(t, "unavailable", func() bool { e, _ := reg.Get("switch.desk_lamp"); return !e.Available })
	waitFor(t, "available and controllable again after the resync", func() bool {
		e, _ := reg.Get("switch.desk_lamp")
		return e.Available && e.Controllable
	})
}

func TestCancelStopsEverything(t *testing.T) {
	runtime.GC()
	before := runtime.NumGoroutine()
	f := newFakeHA(t)
	sink := &recSink{}
	c := newTestClient(t, f, &syncBuffer{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx, sink) }()
	end := func() {
		t.Helper()
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run = %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("Run did not return")
		}
	}
	waitFor(t, "socket", func() bool { return c.Health().Connected })
	if err := c.Run(ctx, sink); err == nil {
		t.Error("a second Run beside the first was accepted")
	}
	end()
	// After the first has ended, another starts over (a person asked).
	again, stop := context.WithCancel(context.Background())
	defer stop()
	cancel = stop
	go func() { done <- c.Run(again, sink) }()
	waitFor(t, "socket again", func() bool { return c.Health().Connected })
	end()
	f.srv.Close()
	waitFor(t, "goroutines back to the baseline", func() bool { return runtime.NumGoroutine() <= before })
}

func TestQueueBounded(t *testing.T) {
	q := newQueue(3)
	for i := 0; i < 3; i++ {
		q.push(ha.StateEvent{EntityID: "switch.a", State: []string{"on", "off", "on"}[i]})
	}
	q.push(ha.StateEvent{EntityID: "switch.b"})
	ev, resync, _ := q.take()
	if len(ev) != 2 || ev[0].State != "on" || resync {
		t.Fatalf("coalesce: %+v resync=%v", ev, resync)
	}
	for _, id := range []string{"switch.a", "switch.b", "switch.c", "switch.d", "switch.e"} {
		q.push(ha.StateEvent{EntityID: id})
	}
	ev, resync, _ = q.take()
	if len(ev) != 0 || !resync {
		t.Fatalf("overflow: %d events resync=%v", len(ev), resync)
	}
	q.registryChanged()
	if _, _, reg := q.take(); !reg {
		t.Error("registry flag lost")
	}
}

func TestStaleRegistryMarks(t *testing.T) {
	f := newFakeHA(t)
	logs := &syncBuffer{}
	sink := &recSink{}
	c := newTestClient(t, f, logs)
	start(t, c, sink)
	waitFor(t, "sync", func() bool { return c.Health().Connected })
	sink.mu.Lock()
	sink.pendingSince = time.Now().Add(-time.Minute)
	sink.mu.Unlock()
	waitFor(t, "stale flag", func() bool { return c.Health().RegistryPendingStale })
	time.Sleep(5 * testTiming.pendingCheck)
	if n := strings.Count(logs.String(), "waiting for a refresh"); n != 1 {
		t.Errorf("%d stale warnings, want 1 (rate-limited)", n)
	}
	sink.mu.Lock()
	sink.pendingSince = time.Time{}
	sink.mu.Unlock()
	waitFor(t, "stale cleared", func() bool { return !c.Health().RegistryPendingStale })
}

func TestResultBeforeIDAndDroppedElements(t *testing.T) {
	f := newFakeHA(t)
	f.resultLast = true
	f.badEntries = true
	sink := &recSink{}
	c := newTestClient(t, f, &syncBuffer{})
	start(t, c, sink)
	waitFor(t, "sync", func() bool { return len(sink.snapshot().dumps) == 1 })
	s := sink.snapshot()
	if s.unit != "°F" {
		t.Errorf("result sent before id not decoded: unit %q", s.unit)
	}
	if !s.incomplete || c.Health().Dropped.Entries != 1 {
		t.Errorf("dropped entry: incomplete=%v health %+v", s.incomplete, c.Health().Dropped)
	}
}

func TestCancelDuringAuth(t *testing.T) {
	// A server that upgrades and then says nothing.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		_, _, _ = c.ReadMessage()
	}))
	defer srv.Close()
	c, err := newClient(Options{Config: ha.Config{URL: srv.URL, Token: testToken}}, timing{
		callTimeout: time.Second, slowCallTimeout: time.Second, sceneCallTimeout: time.Second, requestTimeout: time.Second, handshakeTimeout: time.Minute,
		pingInterval: time.Minute, readTimeout: time.Minute, backoffMin: time.Second, backoffMax: time.Second,
		stableAfter: time.Minute, pollInterval: time.Minute, registryMinGap: time.Second, registryDebounce: time.Second,
		maxMessage: 1 << 20, maxQueued: 10})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx, &recSink{}) }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run waited out the auth handshake after cancel")
	}
}

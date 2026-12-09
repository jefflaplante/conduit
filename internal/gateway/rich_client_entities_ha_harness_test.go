package gateway

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/entities"
	"conduit/internal/entities/ha"
	"conduit/internal/haclient"
	"conduit/internal/policy"
	"conduit/internal/surface"
)

// Test harness for the Home Assistant wiring. The source is real
// (ha.Source); the transport is replaced: tests feed the source directly
// (registries, states, connection) and a fake Caller records service
// calls. Every device, code and token is synthetic.

const (
	haToken     = "ha-test-token-SECRET-9931" // leak-guard:allow (synthetic)
	haAlarmCode = "QZ-2468-HA"
	haStrict    = "alarm_control_panel.strict" // needs a code to arm
)

// haCall is one recorded service call; left is the time the call's
// context had left when it arrived.
type haCall struct {
	domain, service string
	data            map[string]any
	left            time.Duration
}

// fakeHACaller records calls. fn decides each result (nil: success);
// delay makes a call take that long (or until its context ends).
type fakeHACaller struct {
	mu    sync.Mutex
	calls []haCall
	fn    func(service string, data map[string]any) error
	delay time.Duration
}

func (f *fakeHACaller) CallService(ctx context.Context, domain, service string, data map[string]any) error {
	cp := make(map[string]any, len(data))
	for k, v := range data {
		cp[k] = v
	}
	left := time.Duration(0)
	if dl, ok := ctx.Deadline(); ok {
		left = time.Until(dl)
	}
	f.mu.Lock()
	f.calls = append(f.calls, haCall{domain, service, cp, left})
	fn, delay := f.fn, f.delay
	f.mu.Unlock()
	if delay > 0 {
		t := time.NewTimer(delay)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if fn != nil {
		return fn(service, data)
	}
	return nil
}

func (f *fakeHACaller) set(fn func(string, map[string]any) error, delay time.Duration) {
	f.mu.Lock()
	f.fn, f.delay = fn, delay
	f.mu.Unlock()
}

func (f *fakeHACaller) recorded() []haCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]haCall(nil), f.calls...)
}

// fakeHATransport stands in for *haclient.Client's health.
type fakeHATransport struct {
	mu sync.Mutex
	h  haclient.Health
}

func (f *fakeHATransport) Health() haclient.Health {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.h
}

func (f *fakeHATransport) edit(fn func(*haclient.Health)) {
	f.mu.Lock()
	fn(&f.h)
	f.mu.Unlock()
}

// haPanel answers like Home Assistant's alarm panels: disarm and a
// code-required arm of the strict panel need haAlarmCode.
func haPanel(service string, data map[string]any) error {
	code, has := data["code"]
	switch {
	case service == "alarm_disarm" || data["entity_id"] == haStrict && service != "alarm_disarm" && has:
		if code != haAlarmCode {
			return &ha.CallError{Kind: ha.KindWrongCode}
		}
	case data["entity_id"] == haStrict && !has:
		return &ha.CallError{Kind: ha.KindCodeRequired}
	}
	return nil
}

func haAttrs(t *testing.T, js string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(js), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// haStates is what the fake Home Assistant reports.
func haStates(t *testing.T) []ha.StateEvent {
	s := func(id, state, attrs string) ha.StateEvent {
		ev := ha.StateEvent{EntityID: id, State: state}
		if attrs != "" {
			ev.Attributes = haAttrs(t, attrs)
		}
		return ev
	}
	return []ha.StateEvent{
		s("light.living_room", "on", `{"supported_color_modes":["brightness"],"brightness":128,"friendly_name":"Living room"}`),
		s("climate.hallway", "heat", `{"supported_features":131,"hvac_modes":["off","heat","cool"],"min_temp":7,"max_temp":35,"current_temperature":20,"temperature":21,"friendly_name":"Hallway"}`),
		s("lock.back_door", "locked", `{"friendly_name":"Back door"}`),
		s("cover.shed_door", "closed", `{"supported_features":15,"friendly_name":"Shed door"}`),
		s("alarm_control_panel.house", "armed_away", `{"supported_features":3,"code_arm_required":false,"friendly_name":"House alarm"}`),
		s(haStrict, "disarmed", `{"supported_features":7,"code_arm_required":true,"friendly_name":"Strict alarm"}`),
		s("sensor.outdoor_temp", "12.5", `{"unit_of_measurement":"°C","device_class":"temperature"}`),
	}
}

var haShown = []string{"light.living_room", "climate.hallway", "lock.back_door", "cover.shed_door",
	"alarm_control_panel.house", haStrict, "sensor.outdoor_temp"}

func haTestConfig(readOnly bool) *ha.Config {
	return &ha.Config{Enabled: true, URL: "https://ha.example.com", Token: haToken, ReadOnly: readOnly}
}

// attachHA adds a Home Assistant source to h (caller nil: read-only) and
// feeds it registries and states as a synced WebSocket session would.
func attachHA(t *testing.T, h *homeEntities, hc config.HomeConfig, caller ha.Caller, regs ha.Registries, states []ha.StateEvent) (*haWiring, *fakeHATransport) {
	t.Helper()
	tr := &fakeHATransport{h: haclient.Health{Connected: true, Via: "websocket"}}
	w, err := h.addHomeAssistant(hc, caller, tr)
	if err != nil {
		t.Fatal(err)
	}
	sink := haSink{Source: w.src, w: w}
	if err := sink.SetConnected(true); err != nil {
		t.Fatal(err)
	}
	regs.Generation = w.src.RegistryGeneration()
	if err := w.src.SetRegistries(regs); err != nil {
		t.Fatal(err)
	}
	if err := w.src.SetStates(states); err != nil {
		t.Fatal(err)
	}
	return w, tr
}

type haHarness struct {
	*entityHarness
	w      *haWiring
	tr     *fakeHATransport
	caller *fakeHACaller
	hc     config.HomeConfig
}

// newHAHarness builds a gateway whose only source is Home Assistant (no
// MQTT), with a session whose canvas shows every Home Assistant entity.
// The lock and both alarm panels are on the allow list.
func newHAHarness(t *testing.T, readOnly bool) *haHarness {
	t.Helper()
	gw, store, _ := newTestGatewayWithRouter(t)
	logs := &syncBuffer{}
	gw.logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	hub := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	hub.SetDeliverer(gw.deliverSurfaceOp)
	hub.SetHomeDeliverer(gw.deliverHomeOp)
	gw.surface = hub
	rec := &memPolicyRecorder{}
	gw.actionMQTT.audit = policy.New(config.ToolPolicyConfig{}.Resolve(nil), rec)

	hc := config.HomeConfig{
		Enabled:       true,
		HomeAssistant: haTestConfig(readOnly),
		Control:       entities.ControlConfig{Allow: []string{"lock.back_door", "alarm_control_panel.house", haStrict}},
	}
	h, err := newHomeEntities(hc, nil, gw.logger, gw.auditEntityEvent)
	if err != nil {
		t.Fatal(err)
	}
	h.push = newEntityPusher(gw, h.reg)
	h.unsubscribe = h.reg.Subscribe(h.push.onChange)
	h.startSweep()
	gw.homeEntities = h
	t.Cleanup(h.stop)

	caller := &fakeHACaller{fn: haPanel}
	var c ha.Caller
	if !readOnly {
		c = caller
	}
	w, tr := attachHA(t, h, hc, c, ha.Registries{}, haStates(t))

	sess, err := store.GetOrCreateSession("user1", "ws_ha")
	if err != nil {
		t.Fatal(err)
	}
	eh := &entityHarness{gw: gw, h: h, key: sess.Key, audit: rec, logs: logs}
	eh.setCanvas(t, eh.key, haShown...)
	hh := &haHarness{entityHarness: eh, w: w, tr: tr, caller: caller, hc: hc}
	hh.waitTaken(t, "light.living_room")
	return hh
}

// waitTaken waits until the registry holds id from the Home Assistant
// source.
func (hh *haHarness) waitTaken(t *testing.T, id string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if hh.h.reg.SourceOf(id) == hh.w.src.Name() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s never came from home assistant", id)
}

// confirm sends a command, expects needs (confirm or code) and returns
// the token.
func confirmStep(t *testing.T, eh *entityHarness, c *Client, reqID, entity, action, value, needs string) string {
	t.Helper()
	r := eh.command(t, c, entityCmd(reqID, entity, action, value, "", ""))
	tok, _ := r["confirm_token"].(string)
	if r["ok"] != false || r["needs"] != needs || tok == "" {
		t.Fatalf("%s %s: %v, want needs %s", action, entity, r, needs)
	}
	return tok
}

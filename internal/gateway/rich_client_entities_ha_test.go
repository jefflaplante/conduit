package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/entities"
	"conduit/internal/entities/ha"
	"conduit/internal/haclient"
	"conduit/internal/hoststat"
	"conduit/internal/tools/types"
)

// A Home Assistant light is in the client's snapshot, and a tap is
// exactly one service call.
func TestHALightSnapshotAndTap(t *testing.T) {
	hh := newHAHarness(t, false)
	c := hh.client(t, "owner", hh.key)
	got := frameEntities(hh.entityFrame(t, c))
	light := got["light.living_room"]
	if light == nil || light["state"] != "on" || light["available"] != true || light["controllable"] != true || light["name"] != "Living room" {
		t.Fatalf("light in snapshot: %v", light)
	}
	if got["sensor.outdoor_temp"] == nil || got["sensor.outdoor_temp"]["controllable"] != false {
		t.Errorf("sensor: %v", got["sensor.outdoor_temp"])
	}
	r := hh.command(t, c, entityCmd("ec_1", "light.living_room", "turn_off", "", "", ""))
	wantEntityResult(t, r, "ec_1", "light.living_room", "ok")
	calls := hh.caller.recorded()
	if len(calls) != 1 || calls[0].domain != "light" || calls[0].service != "turn_off" || calls[0].data["entity_id"] != "light.living_room" {
		t.Fatalf("calls %+v", calls)
	}
	if strings.Contains(hh.logs.String(), haToken) {
		t.Error("the token is in the log")
	}
}

// A thermostat change asks for a confirmation, then reaches Home
// Assistant with the right data.
func TestHAClimateSet(t *testing.T) {
	hh := newHAHarness(t, false)
	c := hh.client(t, "owner", hh.key)
	tok := confirmStep(t, hh.entityHarness, c, "ec_1", "climate.hallway", "set", `{"target_temperature":22}`, "confirm")
	if len(hh.caller.recorded()) != 0 {
		t.Fatal("called before the confirmation")
	}
	r := hh.command(t, c, entityCmd("ec_2", "climate.hallway", "set", `{"target_temperature":22}`, tok, ""))
	wantEntityResult(t, r, "ec_2", "climate.hallway", "ok")
	calls := hh.caller.recorded()
	if len(calls) != 1 || calls[0].service != "set_temperature" || calls[0].data["temperature"] != 22.0 ||
		calls[0].data["entity_id"] != "climate.hallway" {
		t.Fatalf("calls %+v", calls)
	}
}

// A lock on the allow list asks for a confirmation, then executes.
func TestHALockConfirm(t *testing.T) {
	hh := newHAHarness(t, false)
	c := hh.client(t, "owner", hh.key)
	r := hh.command(t, c, entityCmd("ec_1", "lock.back_door", "unlock", "", "", ""))
	if r["needs"] != "confirm" || r["prompt"] != "Unlock “Back door” (lock.back_door)?" {
		t.Fatalf("first step %v", r)
	}
	r = hh.command(t, c, entityCmd("ec_2", "lock.back_door", "unlock", "", r["confirm_token"].(string), ""))
	wantEntityResult(t, r, "ec_2", "lock.back_door", "ok")
	if calls := hh.caller.recorded(); len(calls) != 1 || calls[0].domain != "lock" || calls[0].service != "unlock" {
		t.Fatalf("calls %+v", calls)
	}
}

// disarm asks for the code; wrong codes count and lock disarm out; the
// code is in no log line and no audit record.
func TestHADisarmCodeAndLockout(t *testing.T) {
	hh := newHAHarness(t, false)
	c := hh.client(t, "owner", hh.key)
	const wrong = "WR-9753-X"
	for i := 0; i < 5; i++ {
		tok := confirmStep(t, hh.entityHarness, c, fmt.Sprintf("d%d", i), "alarm_control_panel.house", "disarm", "", "code")
		r := hh.command(t, c, entityCmd(fmt.Sprintf("e%d", i), "alarm_control_panel.house", "disarm", "", tok, wrong))
		wantEntityResult(t, r, fmt.Sprintf("e%d", i), "alarm_control_panel.house", "denied")
	}
	r := hh.command(t, c, entityCmd("locked", "alarm_control_panel.house", "disarm", "", "", ""))
	wantEntityResult(t, r, "locked", "alarm_control_panel.house", "rate_limited")
	calls := hh.caller.recorded()
	if len(calls) != 5 || calls[0].data["code"] != wrong {
		t.Fatalf("calls %+v", calls)
	}
	logs := hh.logs.String()
	if strings.Contains(logs, wrong) || strings.Contains(fmt.Sprintf("%+v", hh.audit.records()), wrong) {
		t.Error("the code reached the log or the audit")
	}
	if !strings.Contains(logs, "result=wrong_code") || !strings.Contains(logs, "result=code_lockout") {
		t.Errorf("outcomes not logged: %s", logs)
	}
}

// arm → confirm → code required → needs code → executes with the code.
func TestHAArmNeedsCode(t *testing.T) {
	hh := newHAHarness(t, false)
	c := hh.client(t, "owner", hh.key)
	value := `{"mode":"away"}`
	tok := confirmStep(t, hh.entityHarness, c, "a1", haStrict, "arm", value, "confirm")
	r := hh.command(t, c, entityCmd("a2", haStrict, "arm", value, tok, ""))
	codeTok, _ := r["confirm_token"].(string)
	if r["needs"] != "code" || r["prompt"] != "Enter the code to arm “Strict alarm” (alarm_control_panel.strict)" || codeTok == "" || codeTok == tok {
		t.Fatalf("after code required: %v", r)
	}
	r = hh.command(t, c, entityCmd("a3", haStrict, "arm", value, codeTok, haAlarmCode))
	wantEntityResult(t, r, "a3", haStrict, "ok")
	calls := hh.caller.recorded()
	if len(calls) != 2 || calls[0].data["code"] != nil || calls[1].data["code"] != haAlarmCode || calls[1].service != "alarm_arm_away" {
		t.Fatalf("calls %+v", calls)
	}
	// A panel that needs no code arms on the confirmation alone.
	tok = confirmStep(t, hh.entityHarness, c, "h1", "alarm_control_panel.house", "arm", `{"mode":"home"}`, "confirm")
	r = hh.command(t, c, entityCmd("h2", "alarm_control_panel.house", "arm", `{"mode":"home"}`, tok, ""))
	wantEntityResult(t, r, "h2", "alarm_control_panel.house", "ok")
	if strings.Contains(hh.logs.String(), haAlarmCode) || strings.Contains(fmt.Sprintf("%+v", hh.audit.records()), haAlarmCode) {
		t.Error("the code reached the log or the audit")
	}
}

// A light gets the short budget, a lock the long one; a slow lock that
// outlasts the short budget still succeeds.
func TestHACommandTimeouts(t *testing.T) {
	hh := newHAHarness(t, false)
	hh.h.haTimeout, hh.h.slowTimeout = 60*time.Millisecond, 2*time.Second
	c := hh.client(t, "owner", hh.key)

	hh.caller.set(nil, time.Minute) // never answers in time
	start := time.Now()
	r := hh.command(t, c, entityCmd("l1", "light.living_room", "turn_on", "", "", ""))
	wantEntityResult(t, r, "l1", "light.living_room", "unavailable")
	if r["error"] != "No answer in time; it may still have gone through." || r["no_answer"] != true ||
		!strings.Contains(hh.logs.String(), "result=timeout_unknown") {
		t.Errorf("no answer: %v", r)
	}
	if recs := hh.audit.records(); !strings.HasPrefix(recs[len(recs)-1].Purpose, "result=timeout_unknown ") {
		t.Errorf("audit %+v", recs[len(recs)-1])
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("light took %s", d)
	}
	if left := hh.caller.recorded()[0].left; left > 60*time.Millisecond {
		t.Errorf("light budget %s", left)
	}

	hh.caller.set(nil, 150*time.Millisecond) // longer than the short budget
	tok := confirmStep(t, hh.entityHarness, c, "k1", "lock.back_door", "lock", "", "confirm")
	r = hh.command(t, c, entityCmd("k2", "lock.back_door", "lock", "", tok, ""))
	wantEntityResult(t, r, "k2", "lock.back_door", "ok")
	calls := hh.caller.recorded()
	if left := calls[len(calls)-1].left; left < time.Second {
		t.Errorf("lock budget %s, want the slow one", left)
	}

	// The agent path uses the same budgets.
	hh.caller.set(nil, 0)
	for id, slow := range map[string]bool{"light.living_room": false, "cover.shed_door": true} {
		action := "turn_on"
		if slow {
			action = "close"
		}
		p, err := hh.gw.HomePrepare(entities.Command{Entity: id, Action: action})
		if err != nil {
			t.Fatal(err)
		}
		if res := hh.gw.HomeExecute(context.Background(), p.Prepared, types.HomeCaller{Interactive: true}); !res.OK {
			t.Fatalf("%s: %+v", id, res)
		}
		calls := hh.caller.recorded()
		left := calls[len(calls)-1].left
		if slow != (left > time.Second) {
			t.Errorf("agent %s budget %s", id, left)
		}
	}
}

// A thermostat change of mode and temperature is two service calls: it
// gets twice the slow budget, so the second call is not starved.
func TestHAClimateTwoCallsBudget(t *testing.T) {
	hh := newHAHarness(t, false)
	hh.h.haTimeout, hh.h.slowTimeout = 60*time.Millisecond, 2*time.Second
	p, err := hh.gw.HomePrepare(entities.Command{Entity: "climate.hallway", Action: "set",
		Value: map[string]any{"hvac_mode": "cool", "target_temperature": 22}})
	if err != nil {
		t.Fatal(err)
	}
	if res := hh.gw.HomeExecute(context.Background(), p.Prepared, types.HomeCaller{Interactive: true}); !res.OK {
		t.Fatalf("%+v", res)
	}
	calls := hh.caller.recorded()
	if len(calls) != 2 || calls[0].service != "set_hvac_mode" || calls[1].service != "set_temperature" || calls[0].left < 3*time.Second {
		t.Fatalf("calls %+v", calls)
	}
	if d := hh.h.commandTimeout("climate.hallway", map[string]any{"target_temperature": 22}); d != 2*time.Second {
		t.Errorf("one call: %s", d)
	}
	hh.h.haTimeout, hh.h.slowTimeout = 0, 0 // the defaults
	for id, want := range map[string]time.Duration{"light.living_room": 5 * time.Second, "lock.back_door": 20 * time.Second,
		"sensor.unknown": 3 * time.Second} {
		if d := hh.h.commandTimeout(id, nil); d != want {
			t.Errorf("%s: %s, want %s", id, d, want)
		}
	}
}

// Slow commands have their own per-connection bound: they run while the
// shared control bound is full, never fill it, and over their own bound
// are refused (never run inline on the read loop).
func TestHASlowCommandsHaveTheirOwnBound(t *testing.T) {
	hh := newHAHarness(t, false)
	c := hh.client(t, "owner", hh.key)
	c.control = make(chan struct{}, 2)
	c.control <- struct{}{}
	c.control <- struct{}{}
	r := hh.command(t, c, entityCmd("k1", "lock.back_door", "lock", "", "", ""))
	if r["needs"] != "confirm" {
		t.Fatalf("slow command with the shared bound full: %v", r)
	}
	if len(c.control) != 2 {
		t.Errorf("a slow command took a shared slot: %d", len(c.control))
	}
	c.mu.Lock()
	sem := c.slowControl
	c.mu.Unlock()
	if sem == nil || cap(sem) != maxSlowInFlight {
		t.Fatalf("slow bound %v", sem)
	}
	for deadline := time.Now().Add(3 * time.Second); len(sem) > 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the first slow command never released its slot")
		}
	}
	for i := 0; i < maxSlowInFlight; i++ {
		sem <- struct{}{}
	}
	r = hh.command(t, c, entityCmd("k2", "lock.back_door", "lock", "", "", ""))
	wantEntityResult(t, r, "k2", "lock.back_door", "rate_limited")
	if !strings.Contains(hh.logs.String(), "result=busy") {
		t.Error("the refusal was not audited")
	}
	// A fast command is unaffected by the slow bound (it runs inline here,
	// the shared bound being full, as before).
	r = hh.command(t, c, entityCmd("l1", "light.living_room", "turn_on", "", "", ""))
	wantEntityResult(t, r, "l1", "light.living_room", "ok")
	for i := 0; i < maxSlowInFlight; i++ {
		<-sem
	}
	if calls := hh.caller.recorded(); len(calls) != 1 || calls[0].domain != "light" {
		t.Fatalf("calls %+v", calls)
	}
}

// read_only: states, no commands.
func TestHAReadOnly(t *testing.T) {
	hh := newHAHarness(t, true)
	c := hh.client(t, "owner", hh.key)
	if e, _ := hh.gw.HomeGet("light.living_room"); e.Controllable || !e.Available {
		t.Fatalf("read-only light: %+v", e)
	}
	r := hh.command(t, c, entityCmd("l1", "light.living_room", "turn_on", "", "", ""))
	wantEntityResult(t, r, "l1", "light.living_room", "not_controllable")
	if len(hh.caller.recorded()) != 0 {
		t.Fatal("a read-only source called home assistant")
	}
	if st := hh.gw.HomeStatus(); st.HomeAssistant == nil || !st.HomeAssistant.ReadOnly || !st.MQTTUnused || st.ReadOnly {
		t.Errorf("status %+v", st)
	}
}

// home.enabled with only Home Assistant and no MQTT service: the real
// transport is built and run, and stops at shutdown.
func TestHAWithoutMQTT(t *testing.T) {
	gw, _, _ := newTestGatewayWithRouter(t)
	logs := &syncBuffer{}
	gw.logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	gw.mqttService = nil
	cfg := &config.Config{Home: config.HomeConfig{Enabled: true,
		HomeAssistant: &ha.Config{Enabled: true, URL: "http://127.0.0.1:1", Token: haToken}}}
	gw.initHomeEntities(cfg)
	h := gw.homeEntities
	if h == nil || h.ha == nil || h.usesMQTT || h.readOnly || h.z2m != nil {
		t.Fatalf("home entities %+v", h)
	}
	st := gw.HomeStatus()
	if !st.MQTTUnused || st.HomeAssistant == nil || st.HomeAssistant.ReadOnly {
		t.Errorf("status %+v", st)
	}
	// Not connected yet (within the grace period), plain http: a warning,
	// and nothing about MQTT.
	if c, _ := gw.homeCheck(time.Now()); c.State != hoststat.Warn || strings.Contains(c.Detail, "MQTT") ||
		!strings.Contains(c.Detail, "plain http") || !strings.Contains(c.Detail, "waiting for home assistant") ||
		strings.Contains(c.Detail, "127.0.0.1") {
		t.Errorf("check %+v", c)
	}
	done := make(chan struct{})
	go func() { h.stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * homeStopWait):
		t.Fatal("stop did not return")
	}
	select {
	case <-h.ha.done:
	default:
		t.Error("the transport is still running")
	}
	if strings.Contains(logs.String(), haToken) {
		t.Error("the token is in the log")
	}
	if !strings.Contains(logs.String(), "unencrypted") {
		t.Error("no plain-http warning")
	}
	if n := strings.Count(logs.String(), "unencrypted"); n != 1 {
		t.Errorf("plain-http warning logged %d times", n)
	}
}

// With zigbee2mqtt configured, the Home Assistant entities of Zigbee
// devices are skipped (no duplicate), and an id both sources report keeps
// zigbee2mqtt as its command path.
func TestHAWithZigbee2MQTT(t *testing.T) {
	eh := newEntityHarness(t, true)
	hc := config.HomeConfig{Enabled: true, Zigbee2MQTT: &entities.Z2MConfig{}, HomeAssistant: haTestConfig(false)}
	caller := &fakeHACaller{}
	regs := ha.Registries{
		Entries: []ha.RegistryEntry{
			{EntityID: "light.kitchen_ceiling", UniqueID: "z1", Platform: "mqtt", DeviceID: "dz1"},
			{EntityID: "switch.zb_plug", UniqueID: "z2", Platform: "mqtt", DeviceID: "dz2"},
			{EntityID: "switch.desk_lamp", UniqueID: "w1", Platform: "shelly", DeviceID: "dw1"},
		},
		Devices: []ha.Device{
			{ID: "dz1", Identifiers: [][2]string{{"mqtt", "zigbee2mqtt_0x00000000000000a1"}}},
			{ID: "dz2", Identifiers: [][2]string{{"mqtt", "zigbee2mqtt_0x00000000000000b2"}}},
			{ID: "dw1", Identifiers: [][2]string{{"shelly", "acme-1"}}},
		},
	}
	w, _ := attachHA(t, eh.h, hc, caller, regs, []ha.StateEvent{
		{EntityID: "light.kitchen_ceiling", State: "on"},
		{EntityID: "switch.zb_plug", State: "off"},
		{EntityID: "switch.desk_lamp", State: "on"},
		{EntityID: "switch.attic_fan", State: "off"},
	})
	if src := eh.h.reg.SourceOf("light.kitchen_ceiling"); src != eh.h.z2m.Name() {
		t.Errorf("light.kitchen_ceiling from %q", src)
	}
	if _, ok := eh.h.reg.Get("switch.zb_plug"); ok {
		t.Error("a zigbee2mqtt device came through home assistant")
	}
	if src := eh.h.reg.SourceOf("switch.desk_lamp"); src != eh.h.z2m.Name() {
		t.Errorf("an id both sources report is commanded by %q", src)
	}
	if src := eh.h.reg.SourceOf("switch.attic_fan"); src != w.src.Name() {
		t.Errorf("switch.attic_fan from %q", src)
	}
	if st := w.src.Stats(); st.Zigbee != 2 {
		t.Errorf("stats %+v", st)
	}
	c, _ := eh.gw.homeCheck(time.Now())
	if c.State != hoststat.OK || !strings.Contains(c.Detail, "2 zigbee2mqtt devices in home assistant") ||
		!strings.Contains(c.Detail, "mqtt: last message") || !strings.Contains(c.Detail, "skipped 2 zigbee2mqtt") {
		t.Errorf("check %+v", c)
	}
	// The zigbee2mqtt tap still publishes; home assistant is not called.
	cl := eh.client(t, "owner", eh.key)
	r := eh.command(t, cl, entityCmd("ec_1", "light.kitchen_ceiling", "turn_on", "", "", ""))
	wantEntityResult(t, r, "ec_1", "light.kitchen_ceiling", "ok")
	if len(eh.mqtt.published()) != 1 || len(caller.recorded()) != 0 {
		t.Errorf("published %d, called %d", len(eh.mqtt.published()), len(caller.recorded()))
	}
}

// auth_invalid ends the transport for good: Run is not called again and
// the check is crit.
func TestHAAuthInvalidIsTerminal(t *testing.T) {
	hh := newHAHarness(t, false)
	runs := 0
	hh.w.run(func(ctx context.Context, sink haclient.Sink) error {
		runs++
		return haclient.ErrAuthInvalid
	}, hh.gw.logger)
	select {
	case <-hh.w.done:
	case <-time.After(3 * time.Second):
		t.Fatal("run did not return")
	}
	if runs != 1 || !hh.w.authInvalid.Load() || !hh.w.stopped.Load() {
		t.Fatalf("runs %d auth %v stopped %v", runs, hh.w.authInvalid.Load(), hh.w.stopped.Load())
	}
	if c, _ := hh.gw.homeCheck(time.Now()); c.State != hoststat.Crit || !strings.Contains(c.Detail, "rejected the access token") {
		t.Errorf("check %+v", c)
	}
}

// The Home tool's prepare has no topic for Home Assistant entities (never
// exempt: approval always), and an agent arm that needs a code is refused.
func TestHAHomeToolPath(t *testing.T) {
	hh := newHAHarness(t, false)
	p, err := hh.gw.HomePrepare(entities.Command{Entity: "light.living_room", Action: "turn_on"})
	if err != nil || p.Topic != "" || p.Exempt || p.Identity == "" {
		t.Fatalf("prepared %+v %v", p, err)
	}
	p, err = hh.gw.HomePrepare(entities.Command{Entity: haStrict, Action: "arm", Value: map[string]any{"mode": "away"}})
	if err != nil {
		t.Fatal(err)
	}
	res := hh.gw.HomeExecute(context.Background(), p.Prepared, types.HomeCaller{Interactive: true, Approved: true})
	if res.OK || res.Code != entities.CodeDenied || !strings.Contains(res.Error, "ask the user to arm it from the app") {
		t.Errorf("agent arm needing a code: %+v", res)
	}
	if _, err := hh.gw.HomePrepare(entities.Command{Entity: "alarm_control_panel.house", Action: "disarm"}); entities.CodeOf(err) != entities.CodeDenied {
		t.Errorf("agent disarm: %v", err)
	}
}

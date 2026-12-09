package entities

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

func newZ2M(t *testing.T, cfg Z2MConfig) (*Registry, *Z2M, *fakePublisher) {
	t.Helper()
	reg := newReg(t, RegistryOptions{})
	pub := &fakePublisher{}
	z, err := NewZ2M(cfg, reg, pub)
	must(t, err)
	return reg, z, pub
}

func switchExpose(endpoint, prop string) string {
	ep := ""
	if endpoint != "" {
		ep = fmt.Sprintf(`"endpoint":%q,`, endpoint)
	}
	return fmt.Sprintf(`{"type":"switch",%s"features":[{"type":"binary","name":"state","property":%q,"access":7,"value_on":"ON","value_off":"OFF"}]}`, ep, prop)
}

func deviceWith(ieee, name string, exposes ...string) string {
	n, _ := json.Marshal(name)
	return fmt.Sprintf(`{"ieee_address":%q,"friendly_name":%s,"type":"Router","definition":{"exposes":[%s]}}`, ieee, n, strings.Join(exposes, ","))
}

// Finding 1: two exposes of the same type without an endpoint must keep
// their ids across refreshes, whatever the expose order.
func TestZ2MTwinRelaysKeepTheirIDs(t *testing.T) {
	reg, z, _ := newZ2M(t, Z2MConfig{})
	exposes := []string{switchExpose("", "state_left"), switchExpose("", "state_right"), switchExpose("", "state_center")}
	mapping := func() map[string]string {
		out := map[string]string{}
		for _, e := range reg.List(Filter{Domain: DomainSwitch}) {
			msg, err := compile(t, reg, z, e.ID, Command{Action: ActionTurnOn})
			must(t, err)
			out[e.ID] = string(msg.Payload)
		}
		return out
	}
	rng := rand.New(rand.NewSource(1))
	var first map[string]string
	for i := 0; i < 4; i++ {
		rng.Shuffle(len(exposes), func(a, b int) { exposes[a], exposes[b] = exposes[b], exposes[a] })
		send(t, z, "zigbee2mqtt/bridge/devices", "["+deviceWith("0x1", "Twin", exposes...)+"]")
		if i == 0 {
			first = mapping()
			send(t, z, "zigbee2mqtt/Twin", `{"state_left":"ON","state_right":"OFF","state_center":"ON"}`)
			continue
		}
		if got := mapping(); fmt.Sprint(got) != fmt.Sprint(first) {
			t.Fatalf("refresh %d changed id->payload:\n%v\n%v", i, first, got)
		}
	}
	want := map[string]string{
		"switch.twin_left": `{"state_left":"ON"}`, "switch.twin_right": `{"state_right":"ON"}`, "switch.twin_center": `{"state_center":"ON"}`,
	}
	if fmt.Sprint(first) != fmt.Sprint(want) {
		t.Errorf("ids %v", first)
	}
	if mustGet(t, reg, "switch.twin_left").State != "on" || mustGet(t, reg, "switch.twin_right").State != "off" {
		t.Error("carried-over state mixed up")
	}
	// Exact duplicate exposes still get distinct, stable ids.
	for i := 0; i < 3; i++ {
		send(t, z, "zigbee2mqtt/bridge/devices", "["+deviceWith("0x2", "Dup", switchExpose("", "state"), switchExpose("", "state"))+"]")
		if _, ok := reg.Get("switch.dup"); !ok {
			t.Fatal("switch.dup missing")
		}
		if _, ok := reg.Get("switch.dup_2"); !ok {
			t.Fatal("switch.dup_2 missing")
		}
	}
}

// Finding 2: a confirmation and an execution must not reach another device
// that took over the id between check and execution.
func TestZ2MDeviceSwapCannotRedirectCommands(t *testing.T) {
	reg, z, pub := newZ2M(t, Z2MConfig{})
	cover := func(ieee, name string) string {
		return deviceWith(ieee, name, `{"type":"cover","features":[{"type":"enum","name":"state","property":"state","access":7,"values":["OPEN","CLOSE","STOP"]}]}`)
	}
	send(t, z, "zigbee2mqtt/bridge/devices", "["+cover("0xa", "Garage door")+","+cover("0xb", "Shed door")+"]")
	cmd := NewCommander(reg, CommanderOptions{})
	tap := func(token string) Result {
		return cmd.Do(context.Background(), Request{Origin: OriginTap, Conn: "c1", Shown: shownAll, ConfirmToken: NewSecret(token),
			Command: Command{Entity: "cover.garage_door", Action: ActionOpen}})
	}
	r := tap("")
	if r.Needs != NeedsConfirm {
		t.Fatalf("%+v", r)
	}
	checked := mustGet(t, reg, "cover.garage_door") // what the commander validated
	// The two devices swap friendly names.
	send(t, z, "zigbee2mqtt/bridge/devices", "["+cover("0xa", "Shed door")+","+cover("0xb", "Garage door")+"]")
	if got := mustGet(t, reg, "cover.garage_door").Identity; got != "zigbee:0xb" {
		t.Fatalf("after the swap cover.garage_door is %s", got)
	}
	if r := tap(r.ConfirmToken); r.OK || r.Needs != NeedsConfirm {
		t.Errorf("token for the old device confirmed the new one: %+v", r)
	}
	if err := z.Execute(context.Background(), checked, Command{Entity: checked.ID, Action: ActionOpen}); CodeOf(err) != CodeUnavailable {
		t.Errorf("stale entity executed: %v", err)
	}
	if pub.count() != 0 {
		t.Errorf("published %d messages", pub.count())
	}
	// A fresh confirmation for the device that now holds the id works.
	r = tap("")
	if r = tap(r.ConfirmToken); !r.OK || pub.last(t).topic != "zigbee2mqtt/Garage door/set" {
		t.Errorf("fresh confirmation: %+v", r)
	}
}

// Finding 4: friendly names that cannot be used in topics are skipped.
func TestZ2MUnsafeFriendlyNames(t *testing.T) {
	reg, z, _ := newZ2M(t, Z2MConfig{})
	bad := []string{"lamp#1", "lamp+x", "nul\x00", "bridge/request/x", "bridge", "/lead", "trail/", "dou//ble",
		"a/availability", "a/set", "x/get", "bell\x07", "zero\u200bwidth", "line\u2028sep", strings.Repeat("n", 129)}
	list := []string{deviceWith("0x1", "a", switchExpose("", "state")), deviceWith("0x2", "Upstairs/Bedroom lamp", switchExpose("", "state"))}
	for i, name := range bad {
		list = append(list, deviceWith(fmt.Sprintf("0x%x", 100+i), name, switchExpose("", "state")))
	}
	err := z.HandleMessage("zigbee2mqtt/bridge/devices", []byte("["+strings.Join(list, ",")+"]"), true)
	if err == nil || !strings.Contains(err.Error(), "skipped devices") {
		t.Fatalf("no error for skipped names: %v", err)
	}
	if got := ids(reg.List(Filter{})); fmt.Sprint(got) != "[switch.a switch.upstairs_bedroom_lamp]" {
		t.Fatalf("kept %v", got)
	}
	for _, name := range append(bad, "bad\xffutf8", "") {
		if checkFriendlyName(name) == nil {
			t.Errorf("%q accepted", name)
		}
	}
	// With "a/availability" refused, the availability of "a" is applied.
	send(t, z, "zigbee2mqtt/a/availability", "offline")
	if mustGet(t, reg, "switch.a").Available {
		t.Error("availability of a not applied")
	}
	// Our own command echo on a/set is not read as state.
	send(t, z, "zigbee2mqtt/a/availability", "online")
	send(t, z, "zigbee2mqtt/a/set", `{"state":"ON"}`)
	if mustGet(t, reg, "switch.a").State != StateUnknown {
		t.Error("command echo read as state")
	}
	for _, topic := range []string{"z/a+/set", "z/#", "z/\x00", "", "z/\xff"} {
		if safePublishTopic(topic) {
			t.Errorf("topic %q passed the publish check", topic)
		}
	}
	if !safePublishTopic("zigbee2mqtt/Upstairs/Bedroom lamp/set") {
		t.Error("good topic refused")
	}
}

// Finding 5: realistic device lists fit; over-cap or broken lists keep the
// previous device set.
func TestZ2MLargeDeviceList(t *testing.T) {
	reg, z, _ := newZ2M(t, Z2MConfig{})
	pad := `"options":{"transition":1,"retain":false,"optimistic":true},"endpoints":{"1":{"bindings":[%s],"configured_reporting":[%s],"clusters":{"input":["genBasic","genIdentify","genOnOff","genLevelCtrl"],"output":["genOta"]},"scenes":[]}},"description":"%s","model_id":"TS0001","manufacturer":"Acme","power_source":"Mains (single phase)","software_build_id":"1.0.0","date_code":"20200101","interview_completed":true,"interviewing":false,"network_address":1234,"supported":true`
	binding := `{"cluster":"genOnOff","target":{"type":"endpoint","ieee_address":"0x0000000000000000","endpoint":1}}`
	report := `{"cluster":"genOnOff","attribute":"onOff","maximum_report_interval":3600,"minimum_report_interval":0,"reportable_change":0}`
	var list []string
	for i := 0; i < 80; i++ {
		extra := fmt.Sprintf(pad, strings.TrimSuffix(strings.Repeat(binding+",", 20), ","), strings.TrimSuffix(strings.Repeat(report+",", 20), ","), strings.Repeat("d", 2500))
		d := deviceWith(fmt.Sprintf("0x%016x", i+1), fmt.Sprintf("Lamp %d", i), switchExpose("", "state"))
		list = append(list, strings.TrimSuffix(d, "}")+","+extra+"}")
	}
	payload := "[" + strings.Join(list, ",") + "]"
	if len(payload) < 80*7000 {
		t.Fatalf("fixture only %d bytes", len(payload))
	}
	send(t, z, "zigbee2mqtt/bridge/devices", payload)
	if n := len(reg.List(Filter{})); n != 80 {
		t.Fatalf("%d entities from %d bytes", n, len(payload))
	}
	// Broken JSON keeps the previous set.
	if err := z.HandleMessage("zigbee2mqtt/bridge/devices", []byte(payload[:len(payload)/2]), true); err == nil {
		t.Error("truncated list accepted")
	}
	if n := len(reg.List(Filter{})); n != 80 {
		t.Errorf("truncated list wiped the device set: %d", n)
	}
	// Nothing may follow the array.
	one := "[" + deviceWith("0x1", "Desk lamp", switchExpose("", "state")) + "]"
	for _, tail := range []string{" garbage", "]", " []", "{}"} {
		if err := z.HandleMessage("zigbee2mqtt/bridge/devices", []byte(one+tail), true); err == nil {
			t.Errorf("trailing %q accepted", tail)
		}
		if n := len(reg.List(Filter{})); n != 80 {
			t.Errorf("trailing %q replaced the device set: %d", tail, n)
		}
	}
	if err := z.HandleMessage("zigbee2mqtt/bridge/devices", []byte(one+" \n\t"), true); err != nil {
		t.Errorf("trailing whitespace refused: %v", err)
	}

	reg2, small, _ := newZ2M(t, Z2MConfig{MaxDevicesBytes: 64 << 10})
	send(t, small, "zigbee2mqtt/bridge/devices", "["+deviceWith("0x1", "Desk lamp", switchExpose("", "state"))+"]")
	if err := small.HandleMessage("zigbee2mqtt/bridge/devices", []byte(payload), true); err == nil {
		t.Error("over-cap list accepted")
	}
	if got := ids(reg2.List(Filter{})); fmt.Sprint(got) != "[switch.desk_lamp]" {
		t.Errorf("over-cap list replaced the previous set: %v", got)
	}
	if _, err := NewZ2M(Z2MConfig{Name: "neg", MaxDevicesBytes: -1}, reg2, nil); err == nil {
		t.Error("negative cap accepted")
	}
}

// Finding 11: hostile numbers never reach an int conversion.
func TestZ2MNumericHardening(t *testing.T) {
	reg, z, _ := newZ2M(t, Z2MConfig{})
	light := `{"type":"light","features":[{"type":"binary","name":"state","property":"state","access":7},
	 {"type":"numeric","name":"brightness","property":"brightness","access":7,"value_max":1e308},
	 {"type":"numeric","name":"color_temp","property":"color_temp","access":7,"value_min":1e308,"value_max":-5}]}`
	sensor := `{"type":"numeric","name":"power","property":"power","access":1,"unit":"W"}`
	send(t, z, "zigbee2mqtt/bridge/devices", "["+deviceWith("0x1", "Odd", light, sensor)+"]")
	for _, c := range []struct {
		k    float64
		want string
	}{{1000, `{"color_temp":500,"state":"ON"}`}, {20000, `{"color_temp":150,"state":"ON"}`}} {
		msg, err := compile(t, reg, z, "light.odd", Command{Action: ActionTurnOn, Value: map[string]any{"color_temp_k": c.k}})
		if err != nil || string(msg.Payload) != c.want {
			t.Errorf("%v K: %s %v", c.k, msg.Payload, err)
		}
	}
	if msg, _ := compile(t, reg, z, "light.odd", Command{Action: ActionTurnOn, Value: map[string]any{"brightness": 100}}); string(msg.Payload) != `{"brightness":254,"state":"ON"}` {
		t.Errorf("brightness with a hostile value_max: %s", msg.Payload)
	}
	send(t, z, "zigbee2mqtt/Odd", `{"power":12,"color_temp":1e308,"brightness":1e308}`)
	send(t, z, "zigbee2mqtt/Odd", `{"power":1e13}`)
	send(t, z, "zigbee2mqtt/Odd", `{"power":-1e300,"color_temp":-9223372036854775808}`)
	if s := mustGet(t, reg, "sensor.odd_power").State; s != "12" {
		t.Errorf("huge reading rendered: %q", s)
	}
	e := mustGet(t, reg, "light.odd")
	if _, ok := e.Attributes["color_temp_k"]; ok {
		t.Errorf("out-of-range colour temperature kept: %v", e.Attributes)
	}
	if e.Attributes["brightness"] != 100.0 {
		t.Errorf("brightness %v", e.Attributes["brightness"])
	}
}

// Finding 12: covers never command a read-only state property.
func TestZ2MCoverSettability(t *testing.T) {
	reg, z, _ := newZ2M(t, Z2MConfig{})
	posOnly := `{"type":"cover","features":[{"type":"enum","name":"state","property":"state","access":1,"values":["OPEN","CLOSE","STOP"]},
	 {"type":"numeric","name":"position","property":"position","access":7}]}`
	noStop := `{"type":"cover","features":[{"type":"enum","name":"state","property":"state","access":7,"values":["OPEN","CLOSE"]}]}`
	readOnly := `{"type":"cover","features":[{"type":"enum","name":"state","property":"state","access":1,"values":["OPEN","CLOSE"]},
	 {"type":"numeric","name":"position","property":"position","access":1}]}`
	send(t, z, "zigbee2mqtt/bridge/devices", "["+deviceWith("0x1", "Blind", posOnly)+","+deviceWith("0x2", "Gate", noStop)+","+deviceWith("0x3", "Hatch", readOnly)+"]")
	cases := []struct {
		id, action, payload, code string
	}{
		{"cover.blind", ActionOpen, `{"position":100}`, ""},
		{"cover.blind", ActionClose, `{"position":0}`, ""},
		{"cover.blind", ActionStop, "", CodeInvalid},
		{"cover.gate", ActionOpen, `{"state":"OPEN"}`, ""},
		{"cover.gate", ActionStop, "", CodeInvalid},
		{"cover.hatch", ActionOpen, "", CodeNotControllable},
	}
	for _, c := range cases {
		msg, err := compile(t, reg, z, c.id, Command{Action: c.action})
		if c.code != "" {
			if CodeOf(err) != c.code {
				t.Errorf("%s %s: %v", c.id, c.action, err)
			}
			continue
		}
		if err != nil || string(msg.Payload) != c.payload {
			t.Errorf("%s %s: %s %v", c.id, c.action, msg.Payload, err)
		}
	}
	if e := mustGet(t, reg, "cover.blind"); fmt.Sprint(e.Capabilities) != "[position]" || !e.Controllable {
		t.Errorf("blind %+v", e)
	}
	if e := mustGet(t, reg, "cover.hatch"); e.Controllable || len(e.Capabilities) != 0 {
		t.Errorf("hatch %+v", e)
	}
}

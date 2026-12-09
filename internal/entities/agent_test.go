package entities

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
)

// Prepare freezes what the agent's approval is for: the explicit action
// (toggle resolved), the device it was checked against and a description
// written from the registry alone.
func TestCommanderPrepare(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{Allow: []string{"lock.front_door"}})
	p, err := f.cmd.Prepare(Command{Entity: "light.kitchen_ceiling", Action: ActionToggle, Value: map[string]any{}})
	must(t, err)
	if p.Command.Action != ActionTurnOn || p.Command.Value != nil || p.Identity != "fake:1" || p.Tier != TierDirect {
		t.Errorf("prepared %+v", p)
	}
	if p.Text != "Turn on “Kitchen ceiling” (light.kitchen_ceiling)" {
		t.Errorf("text %q", p.Text)
	}
	if p, err = f.cmd.Prepare(Command{Entity: "lock.front_door", Action: ActionUnlock}); err != nil || p.Tier != TierLocked {
		t.Errorf("allowed lock: %+v %v", p, err)
	}
	for _, c := range []struct {
		cmd  Command
		code string
	}{
		{Command{Entity: "alarm_control_panel.house", Action: ActionDisarm}, CodeNotControllable}, // not on allow
		{Command{Entity: "sensor.water_flow", Action: ActionTurnOn}, CodeNotControllable},
		{Command{Entity: "light.nope", Action: ActionTurnOn}, CodeUnavailable},
		{Command{Entity: "switch.desk_lamp", Action: ActionToggle}, CodeInvalid}, // state unknown
		{Command{Entity: "BAD", Action: ActionTurnOn}, CodeInvalid},
	} {
		if p, err := f.cmd.Prepare(c.cmd); CodeOf(err) != c.code || p.Text != "" {
			t.Errorf("%+v: %+v %v, want %s", c.cmd, p, err, c.code)
		}
	}
	f2 := newCmdFixture(t, ControlConfig{Allow: []string{"alarm_control_panel.house"}})
	if _, err := f2.cmd.Prepare(Command{Entity: "alarm_control_panel.house", Action: ActionDisarm}); CodeOf(err) != CodeDenied {
		t.Errorf("disarm prepared: %v", err)
	}
	if len(f.src.calls())+len(f.auditLog())+len(f2.auditLog()) != 0 {
		t.Error("Prepare executed or audited")
	}
}

// An agent request carrying the approved identity runs only while the id
// still names that device; the audit event carries the request's caller.
func TestCommanderAgentIdentityAndAudit(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{})
	req := Request{Origin: OriginAgent, Identity: "fake:1", Caller: "turn s1",
		Command: Command{Entity: "light.kitchen_ceiling", Action: ActionTurnOn}}
	if r := f.cmd.Do(context.Background(), req); !r.OK {
		t.Fatalf("%+v", r)
	}
	a := f.auditLog()[0]
	if a.Caller != "turn s1" || a.Origin != OriginAgent || a.Conn != "" || a.Result != "ok" {
		t.Errorf("audit %+v", a)
	}
	req.Identity = "fake:other"
	if r := f.cmd.Do(context.Background(), req); r.Code != CodeUnavailable {
		t.Errorf("another device's approval ran: %+v", r)
	}
	if n := len(f.src.calls()); n != 1 {
		t.Errorf("%d executions", n)
	}
	if a := f.auditLog()[1]; a.Result != CodeUnavailable || a.Caller != "turn s1" {
		t.Errorf("audit %+v", a)
	}
	if got := f.reg.SourceOf("light.kitchen_ceiling"); got != "fake" {
		t.Errorf("SourceOf = %q", got)
	}
	if got := f.reg.SourceOf("light.nope"); got != "" {
		t.Errorf("SourceOf unknown = %q", got)
	}
}

// An approval prepared for one zigbee device never switches the device
// that takes over its id afterwards.
func TestZ2MPreparedCommandSurvivesNoSwap(t *testing.T) {
	reg, z, pub := newZ2M(t, Z2MConfig{})
	cover := func(ieee, name string) string {
		return deviceWith(ieee, name, `{"type":"cover","features":[{"type":"enum","name":"state","property":"state","access":7,"values":["OPEN","CLOSE","STOP"]}]}`)
	}
	send(t, z, "zigbee2mqtt/bridge/devices", "["+cover("0xa", "Garage door")+","+cover("0xb", "Shed door")+"]")
	cmd := NewCommander(reg, CommanderOptions{})
	p, err := cmd.Prepare(Command{Entity: "cover.garage_door", Action: ActionOpen})
	must(t, err)
	send(t, z, "zigbee2mqtt/bridge/devices", "["+cover("0xa", "Shed door")+","+cover("0xb", "Garage door")+"]")
	r := cmd.Do(context.Background(), Request{Origin: OriginAgent, Identity: p.Identity, Command: p.Command})
	if r.Code != CodeUnavailable || pub.count() != 0 {
		t.Fatalf("swapped device commanded: %+v, %d published", r, pub.count())
	}
}

func TestZ2MClassifyTopic(t *testing.T) {
	reg, z, _ := newZ2M(t, Z2MConfig{})
	if info := z.ClassifyTopic("zigbee2mqtt/Desk lamp/set"); !info.UnderBase || info.DeviceList || info.Role != TopicOther {
		t.Fatalf("before any device list: %+v", info)
	}
	if !z.DevicesReceived().IsZero() {
		t.Fatal("device list reported before any arrived")
	}
	powerSensor := `{"type":"numeric","name":"power","property":"power","access":1,"unit":"W"}`
	send(t, z, "zigbee2mqtt/bridge/devices", "["+
		deviceWith("0x1", "Desk lamp", switchExpose("", "state"))+","+
		deviceWith("0x2", "Upstairs", switchExpose("", "state"))+","+
		deviceWith("0x3", "Upstairs/set/Fan", switchExpose("", "state"))+","+
		deviceWith("0x5", "Coffee plug", switchExpose("", "state"), powerSensor)+","+
		deviceWith("0x4", "Bare")+"]")
	if z.DevicesReceived().IsZero() || z.BaseTopic() != "zigbee2mqtt" {
		t.Fatal("device list not recorded")
	}
	type want struct {
		under bool
		role  TopicRole
		ids   string
	}
	for topic, w := range map[string]want{
		"zigbee2mqtt/bridge":                       {true, TopicBridge, "[]"},
		"zigbee2mqtt/bridge/request/permit_join":   {true, TopicBridge, "[]"},
		"zigbee2mqtt/bridge/request/device/remove": {true, TopicBridge, "[]"},
		"zigbee2mqtt/Desk lamp/set":                {true, TopicCommand, "[switch.desk_lamp]"},
		"zigbee2mqtt/Desk lamp/set/state":          {true, TopicCommand, "[switch.desk_lamp]"},
		"zigbee2mqtt/Desk lamp":                    {true, TopicDeviceState, "[switch.desk_lamp]"},
		"zigbee2mqtt/Desk lamp/availability":       {true, TopicDeviceState, "[switch.desk_lamp]"},
		"zigbee2mqtt/Desk lamp/get":                {true, TopicDeviceOther, "[switch.desk_lamp]"},
		"zigbee2mqtt/Upstairs/set":                 {true, TopicCommand, "[switch.upstairs]"},
		"zigbee2mqtt/Upstairs/set/Fan/set":         {true, TopicCommand, "[switch.upstairs_set_fan]"}, // longest name wins
		"zigbee2mqtt/Coffee plug/set":              {true, TopicCommand, "[sensor.coffee_plug_power switch.coffee_plug]"},
		"zigbee2mqtt/Unknown/set":                  {true, TopicOther, "[]"},
		"zigbee2mqtt/Bare/set":                     {true, TopicOther, "[]"}, // no entity derived: not known
		"zigbee2mqtt":                              {true, TopicOther, "[]"},
		"zigbee2mqtt/desk lamp/set":                {true, TopicOther, "[]"}, // topics are case-sensitive
		"zigbee2mqttx/Desk lamp/set":               {false, TopicOther, "[]"},
		"acme/Desk lamp/set":                       {false, TopicOther, "[]"},
	} {
		info := z.ClassifyTopic(topic)
		var got []string
		for _, e := range info.Entities {
			if !e.InRegistry || e.View.ID != e.ID {
				t.Errorf("%q: %s not in the registry view", topic, e.ID)
			}
			got = append(got, e.ID)
		}
		sort.Strings(got)
		if info.UnderBase != w.under || info.Role != w.role || fmt.Sprint(got) != w.ids || info.UnderBase && !info.DeviceList {
			t.Errorf("%q: %+v %v, want %+v", topic, info, got, w)
		}
	}
	for _, e := range z.ClassifyTopic("zigbee2mqtt/Coffee plug/set").Entities {
		if e.Commandable != (e.ID == "switch.coffee_plug") {
			t.Errorf("%s commandable = %v", e.ID, e.Commandable)
		}
	}
	if e := mustGet(t, reg, "switch.desk_lamp"); e.Tier != TierDirect || !e.Controllable {
		t.Errorf("fixture: %+v", e)
	}
}

// An entity the registry refused (full) is reported as not in it, so a
// caller can tell a device that is only partly in the registry.
func TestZ2MClassifyTopicPartialRegistry(t *testing.T) {
	reg := newReg(t, RegistryOptions{MaxEntities: 1})
	z, err := NewZ2M(Z2MConfig{}, reg, &fakePublisher{})
	must(t, err)
	lockExpose := `{"type":"lock","features":[{"type":"binary","name":"state","property":"state","access":7,"value_on":"LOCK","value_off":"UNLOCK"}]}`
	_ = z.HandleMessage("zigbee2mqtt/bridge/devices", []byte("["+deviceWith("0x1", "Combo", switchExpose("", "state_l1"), lockExpose)+"]"), true)
	info := z.ClassifyTopic("zigbee2mqtt/Combo/set")
	in := 0
	for _, e := range info.Entities {
		if e.InRegistry {
			in++
		}
	}
	if info.Role != TopicCommand || len(info.Entities) != 2 || in != 1 {
		t.Fatalf("%+v", info)
	}
}

func TestRegistryCounts(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{Allow: []string{"lock.front_door"}})
	total, avail, ctrl := f.reg.Counts()
	all := f.reg.List(Filter{})
	wantAvail, wantCtrl := 0, 0
	for _, e := range all {
		if e.Available {
			wantAvail++
		}
		if e.Controllable {
			wantCtrl++
		}
	}
	if total != len(all) || avail != wantAvail || ctrl != wantCtrl || total != 8 || avail != 7 {
		t.Errorf("counts %d %d %d, want %d %d %d", total, avail, ctrl, len(all), wantAvail, wantCtrl)
	}
	if a, b, c := newReg(t, RegistryOptions{}).Counts(); a+b+c != 0 {
		t.Error("an empty registry counts something")
	}
}

// What a human approves is exactly what runs: numbers are rounded to the
// precision the description shows before it is written.
func TestPrepareCanonicalValue(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{})
	p, err := f.cmd.Prepare(Command{Entity: "light.kitchen_ceiling", Action: ActionTurnOn, Value: map[string]any{"brightness": 40.6, "color_temp_k": 2700.4}})
	must(t, err)
	if p.Command.Value["brightness"] != 41.0 || p.Command.Value["color_temp_k"] != 2700.0 ||
		p.Text != "Turn on “Kitchen ceiling” (light.kitchen_ceiling), brightness 41, color_temp_k 2700" {
		t.Errorf("light: %+v %q", p.Command.Value, p.Text)
	}
	p, err = f.cmd.Prepare(Command{Entity: "climate.hallway", Action: ActionSet, Value: map[string]any{"target_temperature": 20.96}})
	must(t, err)
	if p.Command.Value["target_temperature"] != 21.0 || !strings.HasSuffix(p.Text, "target_temperature 21") {
		t.Errorf("climate: %+v %q", p.Command.Value, p.Text)
	}
	p, err = f.cmd.Prepare(Command{Entity: "climate.hallway", Action: ActionSet, Value: map[string]any{"target_temperature": 20.44}})
	must(t, err)
	if p.Command.Value["target_temperature"] != 20.4 || !strings.HasSuffix(p.Text, "target_temperature 20.4") {
		t.Errorf("climate: %+v %q", p.Command.Value, p.Text)
	}
	// Just above 0 is the minimum, never off; exactly 0 stays 0.
	for _, c := range []struct {
		action string
		in     float64
		want   float64
	}{{ActionSet, 0.4, 1}, {ActionTurnOn, 0.4, 1}, {ActionSet, 0.001, 1}, {ActionSet, 0, 0}, {ActionSet, 1.4, 1}, {ActionSet, 99.6, 100}} {
		p, err := f.cmd.Prepare(Command{Entity: "light.kitchen_ceiling", Action: c.action, Value: map[string]any{"brightness": c.in}})
		must(t, err)
		if p.Command.Value["brightness"] != c.want {
			t.Errorf("%s brightness %v -> %v, want %v", c.action, c.in, p.Command.Value["brightness"], c.want)
		}
	}
	for k, in := range map[string]float64{"percentage": 0.2, "position": 0.9} {
		if got := canonicalValue(map[string]any{k: in})[k]; got != 1.0 {
			t.Errorf("%s %v -> %v", k, in, got)
		}
		if got := canonicalValue(map[string]any{k: 0.0})[k]; got != 0.0 {
			t.Errorf("%s 0 -> %v", k, got)
		}
	}
	if got := canonicalValue(map[string]any{"color_temp_k": 0.4})["color_temp_k"]; got != 0.0 {
		t.Errorf("color_temp_k keeps plain rounding: %v", got)
	}
	// The value executed is the prepared one.
	in := map[string]any{"brightness": 33.3}
	p, err = f.cmd.Prepare(Command{Entity: "light.kitchen_ceiling", Action: ActionTurnOn, Value: in})
	must(t, err)
	in["brightness"] = 99.0
	if r := f.cmd.Do(context.Background(), Request{Origin: OriginAgent, Identity: p.Identity, Command: p.Command}); !r.OK {
		t.Fatal(r)
	}
	if got := f.src.calls(); got[len(got)-1].Value["brightness"] != 33.0 {
		t.Errorf("executed %+v", got[len(got)-1].Value)
	}
}

// An agent request without the identity it was prepared for is refused.
func TestAgentRequestWithoutIdentity(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{})
	r := f.cmd.Do(context.Background(), Request{Origin: OriginAgent, Command: Command{Entity: "light.kitchen_ceiling", Action: ActionTurnOn}})
	if r.OK || r.Code != CodeUnavailable || len(f.src.calls()) != 0 {
		t.Fatalf("%+v", r)
	}
	// Taps do not need it: their confirmation tokens carry the identity.
	if r := f.tap("c1", "light.kitchen_ceiling", ActionTurnOn, nil, "", ""); !r.OK {
		t.Errorf("tap: %+v", r)
	}
}

package entities

import (
	"context"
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
	if !z.DevicesReceived().IsZero() {
		t.Fatal("device list reported before any arrived")
	}
	send(t, z, "zigbee2mqtt/bridge/devices", "["+
		deviceWith("0x1", "Desk lamp", switchExpose("", "state"))+","+
		deviceWith("0x2", "Upstairs", switchExpose("", "state"))+","+
		deviceWith("0x3", "Upstairs/set/Fan", switchExpose("", "state"))+","+
		deviceWith("0x4", "Bare")+"]")
	if z.DevicesReceived().IsZero() {
		t.Fatal("device list not recorded")
	}
	if z.BaseTopic() != "zigbee2mqtt" {
		t.Fatal(z.BaseTopic())
	}
	_, bare := reg.Get("switch.bare")
	for topic, want := range map[string]struct {
		role TopicRole
		ids  string
	}{
		"zigbee2mqtt/bridge":                       {TopicBridge, ""},
		"zigbee2mqtt/bridge/request/permit_join":   {TopicBridge, ""},
		"zigbee2mqtt/bridge/request/device/remove": {TopicBridge, ""},
		"zigbee2mqtt/Desk lamp/set":                {TopicCommand, "switch.desk_lamp"},
		"zigbee2mqtt/Desk lamp/set/state":          {TopicCommand, "switch.desk_lamp"},
		"zigbee2mqtt/Desk lamp":                    {TopicDeviceState, "switch.desk_lamp"},
		"zigbee2mqtt/Desk lamp/availability":       {TopicDeviceState, "switch.desk_lamp"},
		"zigbee2mqtt/Desk lamp/get":                {TopicOther, ""},
		"zigbee2mqtt/Upstairs/set":                 {TopicCommand, "switch.upstairs"},
		"zigbee2mqtt/Upstairs/set/Fan/set":         {TopicCommand, "switch.upstairs_set_fan"}, // longest name wins
		"zigbee2mqtt/Unknown/set":                  {TopicOther, ""},
		"zigbee2mqtt":                              {TopicOther, ""},
		"zigbee2mqttx/Desk lamp/set":               {TopicOther, ""},
		"acme/Desk lamp/set":                       {TopicOther, ""},
		"zigbee2mqtt/desk lamp/set":                {TopicOther, ""}, // topics are case-sensitive
	} {
		role, es := z.ClassifyTopic(topic)
		got := ""
		if len(es) > 0 {
			got = es[0].ID
		}
		if role != want.role || got != want.ids || len(es) > 1 {
			t.Errorf("%q: %s %v, want %s %s", topic, role, ids(es), want.role, want.ids)
		}
	}
	// A device the source derives nothing from is not one it knows.
	if role, es := z.ClassifyTopic("zigbee2mqtt/Bare/set"); bare || role != TopicOther || len(es) != 0 {
		t.Errorf("a device with no entities: %s %v", role, ids(es))
	}
	if e := mustGet(t, reg, "switch.desk_lamp"); e.Tier != TierDirect || !e.Controllable {
		t.Errorf("fixture: %+v", e)
	}
}

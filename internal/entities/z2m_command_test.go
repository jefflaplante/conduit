package entities

import (
	"context"
	"testing"
)

func TestZ2MCompile(t *testing.T) {
	reg, z, _, _ := newZ2MFixture(t, nil)
	cases := []struct {
		id      string
		cmd     Command
		topic   string
		payload string
		code    string // expected error code; "" = success
	}{
		{"light.kitchen_ceiling", Command{Action: ActionTurnOn}, "zigbee2mqtt/Kitchen ceiling/set", `{"state":"ON"}`, ""},
		{"light.kitchen_ceiling", Command{Action: ActionTurnOff}, "zigbee2mqtt/Kitchen ceiling/set", `{"state":"OFF"}`, ""},
		{"light.kitchen_ceiling", Command{Action: ActionTurnOn, Value: map[string]any{"brightness": 1.0}}, "", `{"brightness":3,"state":"ON"}`, ""},
		{"light.kitchen_ceiling", Command{Action: ActionTurnOn, Value: map[string]any{"brightness": 100}}, "", `{"brightness":254,"state":"ON"}`, ""},
		{"light.kitchen_ceiling", Command{Action: ActionTurnOn, Value: map[string]any{"color_temp_k": 2700.0}}, "", `{"color_temp":370,"state":"ON"}`, ""},
		{"light.kitchen_ceiling", Command{Action: ActionTurnOn, Value: map[string]any{"color_temp_k": 9000.0}}, "", `{"color_temp":153,"state":"ON"}`, ""}, // clamped
		{"light.kitchen_ceiling", Command{Action: ActionSet, Value: map[string]any{"brightness": 40.0}}, "", `{"brightness":102,"state":"ON"}`, ""},
		{"light.kitchen_ceiling", Command{Action: ActionSet, Value: map[string]any{"brightness": 0.0}}, "", `{"state":"OFF"}`, ""},
		{"light.kitchen_ceiling", Command{Action: ActionTurnOn, Value: map[string]any{"brightness": 0.0}}, "", "", CodeInvalid},
		{"light.kitchen_ceiling", Command{Action: ActionTurnOn, Value: map[string]any{"brightness": 101.0}}, "", "", CodeInvalid},
		{"light.kitchen_ceiling", Command{Action: ActionTurnOn, Value: map[string]any{"brightness": "50"}}, "", "", CodeInvalid},
		{"light.kitchen_ceiling", Command{Action: ActionTurnOn, Value: map[string]any{"color_temp_k": 500.0}}, "", "", CodeInvalid},
		{"light.kitchen_ceiling", Command{Action: ActionTurnOn, Value: map[string]any{"flash": 2.0}}, "", "", CodeInvalid},
		{"light.kitchen_ceiling", Command{Action: ActionTurnOff, Value: map[string]any{"brightness": 2.0}}, "", "", CodeInvalid},
		{"light.kitchen_ceiling", Command{Action: ActionToggle}, "", "", CodeInvalid}, // never a blind TOGGLE
		{"light.kitchen_ceiling", Command{Action: ActionOpen}, "", "", CodeInvalid},
		{"light.upstairs_bedroom_lamp", Command{Action: ActionTurnOn}, "zigbee2mqtt/Upstairs/Bedroom lamp/set", `{"state":"ON"}`, ""},
		{"light.upstairs_bedroom_lamp", Command{Action: ActionTurnOn, Value: map[string]any{"brightness": 50.0}}, "", "", CodeInvalid},
		{"switch.hall_switch_l2", Command{Action: ActionTurnOn}, "zigbee2mqtt/Hall switch/set", `{"state_l2":"ON"}`, ""},
		{"switch.hall_switch_l1", Command{Action: ActionTurnOff}, "zigbee2mqtt/Hall switch/set", `{"state_l1":"OFF"}`, ""},
		{"cover.garage_door", Command{Action: ActionOpen}, "zigbee2mqtt/Garage door/set", `{"state":"OPEN"}`, ""},
		{"cover.garage_door", Command{Action: ActionClose}, "", `{"state":"CLOSE"}`, ""},
		{"cover.garage_door", Command{Action: ActionStop}, "", `{"state":"STOP"}`, ""},
		{"cover.garage_door", Command{Action: ActionSet, Value: map[string]any{"position": 30.0}}, "", `{"position":30}`, ""},
		{"cover.garage_door", Command{Action: ActionSet, Value: map[string]any{"position": 130.0}}, "", "", CodeInvalid},
		{"cover.garage_door", Command{Action: ActionTurnOn}, "", "", CodeInvalid},
		{"lock.front_door", Command{Action: ActionLock}, "zigbee2mqtt/Front door/set", `{"state":"LOCK"}`, ""},
		{"lock.front_door", Command{Action: ActionUnlock}, "", `{"state":"UNLOCK"}`, ""},
		{"sensor.coffee_plug_power", Command{Action: ActionTurnOn}, "", "", CodeNotControllable},
		{"switch.nope", Command{Action: ActionTurnOn}, "", "", CodeUnavailable},
	}
	for i, c := range cases {
		msg, err := compile(t, reg, z, c.id, c.cmd)
		if c.code != "" {
			if err == nil || CodeOf(err) != c.code {
				t.Errorf("case %d: err %v, want code %s", i, err, c.code)
			}
			continue
		}
		if err != nil {
			t.Errorf("case %d: %v", i, err)
			continue
		}
		if c.topic != "" && msg.Topic != c.topic {
			t.Errorf("case %d: topic %q want %q", i, msg.Topic, c.topic)
		}
		if string(msg.Payload) != c.payload {
			t.Errorf("case %d: payload %s want %s", i, msg.Payload, c.payload)
		}
	}
}

func TestZ2MCompileRespectsValueOnOff(t *testing.T) {
	reg := newReg(t, RegistryOptions{})
	z, err := NewZ2M(Z2MConfig{}, reg, &fakePublisher{})
	if err != nil {
		t.Fatal(err)
	}
	send(t, z, "zigbee2mqtt/bridge/devices", `[{"ieee_address":"0x1","friendly_name":"Relay","definition":{"exposes":[
	 {"type":"switch","features":[{"type":"binary","name":"state","property":"relay","access":7,"value_on":true,"value_off":false}]}]}}]`)
	msg, err := compile(t, reg, z, "switch.relay", Command{Action: ActionTurnOn})
	if err != nil || string(msg.Payload) != `{"relay":true}` {
		t.Fatalf("%s %v", msg.Payload, err)
	}
	send(t, z, "zigbee2mqtt/Relay", `{"relay":false}`)
	if mustGet(t, reg, "switch.relay").State != "off" {
		t.Error("bool value_off not recognized")
	}
}

func TestZ2MExecuteOfflineAndPublishErrors(t *testing.T) {
	reg, z, pub, _ := newZ2MFixture(t, nil)
	e := mustGet(t, reg, "switch.desk_lamp")
	if err := z.Execute(context.Background(), e, Command{Entity: e.ID, Action: ActionTurnOn}); err != nil {
		t.Fatal(err)
	}
	if got := pub.last(t); got.topic != "zigbee2mqtt/Desk lamp/set" || got.payload != `{"state":"ON"}` {
		t.Errorf("published %+v", got)
	}
	send(t, z, "zigbee2mqtt/Desk lamp/availability", "offline")
	if err := z.Execute(context.Background(), e, Command{Entity: e.ID, Action: ActionTurnOn}); CodeOf(err) != CodeUnavailable {
		t.Errorf("offline device: %v", err)
	}
	send(t, z, "zigbee2mqtt/Desk lamp/availability", "online")
	send(t, z, "zigbee2mqtt/bridge/state", "offline")
	if err := z.Execute(context.Background(), e, Command{Entity: e.ID, Action: ActionTurnOn}); CodeOf(err) != CodeUnavailable {
		t.Errorf("offline bridge: %v", err)
	}
	send(t, z, "zigbee2mqtt/bridge/state", "online")
	pub.err = errBroker
	if err := z.Execute(context.Background(), e, Command{Entity: e.ID, Action: ActionTurnOn}); CodeOf(err) != CodeFailed {
		t.Errorf("publish error: %v", err)
	}
}

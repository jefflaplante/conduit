package entities

import (
	"errors"
	"strings"
	"testing"
)

// Synthetic devices for the raw-publish check.
const (
	rawOnOff    = `{"type":"binary","name":"state","property":"state","access":7,"value_on":"ON","value_off":"OFF"}`
	rawBright   = `{"type":"numeric","name":"brightness","property":"brightness","access":7,"value_min":0,"value_max":254}`
	rawLight    = `{"type":"light","features":[` + rawOnOff + `,` + rawBright + `]}`
	rawPowerOn  = `{"type":"enum","name":"power_on_behavior","property":"power_on_behavior","access":7,"values":["off","on","previous"]}`
	rawContact  = `{"type":"binary","name":"contact","property":"contact","access":1,"value_on":false,"value_off":true}`
	rawTrigger  = `{"type":"binary","name":"trigger","property":"trigger","access":2,"value_on":true,"value_off":false}`
	rawClimate  = `{"type":"climate","features":[{"type":"numeric","name":"occupied_heating_setpoint","property":"occupied_heating_setpoint","access":7},{"type":"enum","name":"system_mode","property":"system_mode","access":7,"values":["off","heat"]}]}`
	rawTemp     = `{"type":"numeric","name":"temperature","property":"temperature","access":1,"unit":"°C"}`
	rawBattery  = `{"type":"numeric","name":"battery","property":"battery","access":1,"unit":"%"}`
	rawLockRO   = `{"type":"lock","features":[{"type":"binary","name":"state","property":"state","access":1,"value_on":"LOCK","value_off":"UNLOCK"}]}`
	rawCover    = `{"type":"cover","features":[{"type":"enum","name":"state","property":"state","access":3,"values":["OPEN","CLOSE","STOP"]}]}`
	rawPower    = `{"type":"numeric","name":"power","property":"power","access":1,"unit":"W"}`
	rawCoverPos = `{"type":"cover","endpoint":"b","features":[{"type":"numeric","name":"position","property":"position","access":7,"value_min":0,"value_max":100}]}`
)

func rawFixture(t *testing.T) (*Registry, *Z2M) {
	t.Helper()
	reg, z, _ := newZ2M(t, Z2MConfig{})
	send(t, z, "zigbee2mqtt/bridge/devices", "["+strings.Join([]string{
		deviceWith("0x1", "Garage opener", rawContact, rawTrigger),
		deviceWith("0x2", "Hall thermostat", rawClimate, rawTemp, rawBattery),
		deviceWith("0x3", "Side door", rawLockRO),
		deviceWith("0x4", "Desk light", rawLight, rawPowerOn),
		deviceWith("0x5", "Two gang", switchExpose("l1", "state_l1"), switchExpose("l2", "state_l2")),
		deviceWith("0x6", "Coffee plug", switchExpose("", "state"), rawPower),
		deviceWith("0x7", "Shed combo", rawLight, rawCover),
		deviceWith("0x8", "Blind", rawCoverPos),
	}, ",")+"]")
	return reg, z
}

func rawReason(err error) string {
	var re *RawPublishError
	if errors.As(err, &re) {
		return re.Reason
	}
	if err != nil {
		return "untyped: " + err.Error()
	}
	return "ok"
}

func TestCheckRawPublish(t *testing.T) {
	_, z := rawFixture(t)
	cases := []struct {
		topic, payload, want string
	}{
		// The reviewer's devices: a control the model does not map.
		{"zigbee2mqtt/Garage opener/set", `{"trigger":true}`, RawNoCommandable},
		{"zigbee2mqtt/Hall thermostat/set", `{"occupied_heating_setpoint":30}`, RawNoCommandable},
		{"zigbee2mqtt/Hall thermostat/set", `{"system_mode":"heat"}`, RawNoCommandable},
		{"zigbee2mqtt/Side door/set", `{"state":"UNLOCK"}`, RawNonDirect},
		// A light: only the properties its entity governs.
		{"zigbee2mqtt/Desk light/set", `{"state":"ON"}`, "ok"},
		{"zigbee2mqtt/Desk light/set", `{"state":"ON","brightness":120,"transition":1}`, "ok"},
		{"zigbee2mqtt/Desk light/set", ` {"state":"ON"} `, "ok"},
		{"zigbee2mqtt/Desk light/set", `{"state":"ON","power_on_behavior":"on"}`, RawUnmappedKey},
		{"zigbee2mqtt/Desk light/set", `{"transition":1}`, "ok"},
		{"zigbee2mqtt/Desk light/set", `{}`, RawInvalidPayload},
		{"zigbee2mqtt/Desk light/set", `ON`, RawInvalidPayload},
		{"zigbee2mqtt/Desk light/set", `null`, RawInvalidPayload},
		{"zigbee2mqtt/Desk light/set", `[{"state":"ON"}]`, RawInvalidPayload},
		{"zigbee2mqtt/Desk light/set", `{"state":"ON"}{"power_on_behavior":"on"}`, RawInvalidPayload},
		{"zigbee2mqtt/Desk light/set", `{"state":"ON"}]`, RawInvalidPayload},
		{"zigbee2mqtt/Desk light/set", `{"state":"ON"}}`, RawInvalidPayload},
		{"zigbee2mqtt/Desk light/set", "{\"state\":\"ON\"}\n\t ", "ok"},
		{"zigbee2mqtt/Desk light/set", `{"state":{"power_on_behavior":"on"}}`, RawInvalidPayload},
		{"zigbee2mqtt/Desk light/set", `{"state":["ON"]}`, RawInvalidPayload},
		{"zigbee2mqtt/Desk light/set", `{"state":null}`, RawInvalidPayload},
		{"zigbee2mqtt/Desk light/set", `{"state":"ON","transition":{"x":1}}`, RawInvalidPayload},
		{"zigbee2mqtt/Desk light/set", `{"state":"ON","brightness":120,"transition":0.5}`, "ok"},
		{"zigbee2mqtt/Desk light/set", `{"state":true}`, "ok"},
		{"zigbee2mqtt/Desk light/set/state", `ON`, "ok"},
		{"zigbee2mqtt/Desk light/set/brightness", `10`, "ok"},
		{"zigbee2mqtt/Desk light/set/power_on_behavior", `on`, RawUnmappedKey},
		{"zigbee2mqtt/Desk light/set/trigger", `true`, RawUnmappedKey},
		{"zigbee2mqtt/Desk light/set/state/extra", `ON`, RawUnmappedKey},
		{"zigbee2mqtt/Desk light/set/", `ON`, RawUnmappedKey},
		{"zigbee2mqtt/Desk light/set/transition", `1`, RawUnmappedKey},
		// A two-gang switch: its own gangs only.
		{"zigbee2mqtt/Two gang/set", `{"state_l1":"ON"}`, "ok"},
		{"zigbee2mqtt/Two gang/set", `{"state_l1":"ON","state_l2":"OFF"}`, "ok"},
		{"zigbee2mqtt/Two gang/set", `{"state_l3":"ON"}`, RawUnmappedKey},
		{"zigbee2mqtt/Two gang/set", `{"state":"ON"}`, RawUnmappedKey},
		// A metering plug: the power sensor does not stand in the way.
		{"zigbee2mqtt/Coffee plug/set", `{"state":"OFF"}`, "ok"},
		{"zigbee2mqtt/Coffee plug/set", `{"power":0}`, RawUnmappedKey},
		// A direct light and a confirm-tier cover in one device.
		{"zigbee2mqtt/Shed combo/set", `{"state":"ON"}`, RawNonDirect},
		{"zigbee2mqtt/Blind/set", `{"position":50}`, RawNonDirect},
		// Not a set topic of a known device.
		{"zigbee2mqtt/bridge/request/permit_join", `{"value":true}`, RawBridge},
		{"zigbee2mqtt/Unknown/set", `{"state":"ON"}`, RawUnknownDevice},
		{"zigbee2mqtt/Desk light", `{"state":"ON"}`, RawNotSetTopic},
		{"zigbee2mqtt/Desk light/get", `{"state":""}`, RawNotSetTopic},
		// Outside the base topic: not this source's.
		{"acme/Desk light/set", `anything`, "ok"},
	}
	big := `{"state":"` + strings.Repeat("x", 4<<10) + `"}`
	cases = append(cases, struct{ topic, payload, want string }{"zigbee2mqtt/Desk light/set", big, RawInvalidPayload})
	for _, c := range cases {
		if got := rawReason(z.CheckRawPublish(c.topic, []byte(c.payload))); got != c.want {
			t.Errorf("%s %s: %s, want %s", c.topic, c.payload, got, c.want)
		}
	}
}

func TestCheckRawPublishPolicyAndState(t *testing.T) {
	// Before any device list, nothing under the base topic.
	_, z, _ := newZ2M(t, Z2MConfig{})
	if got := rawReason(z.CheckRawPublish("zigbee2mqtt/Desk light/set", []byte(`{"state":"ON"}`))); got != RawNoDeviceList {
		t.Errorf("before the device list: %s", got)
	}
	// Publishing off: nothing is controllable.
	reg := newReg(t, RegistryOptions{})
	ro, err := NewZ2M(Z2MConfig{}, reg, nil)
	must(t, err)
	send(t, ro, "zigbee2mqtt/bridge/devices", "["+deviceWith("0x4", "Desk light", rawLight)+"]")
	if got := rawReason(ro.CheckRawPublish("zigbee2mqtt/Desk light/set", []byte(`{"state":"ON"}`))); got != RawNotControlled {
		t.Errorf("read-only: %s", got)
	}
	// A policy override that makes the light confirm-tier refuses it.
	reg2, z2 := rawFixture(t)
	p, err := NewPolicy(ControlConfig{Entities: map[string]EntityOverride{"light.desk_light": {Tier: TierConfirm}}})
	must(t, err)
	reg2.SetPolicy(p)
	if got := rawReason(z2.CheckRawPublish("zigbee2mqtt/Desk light/set", []byte(`{"state":"ON"}`))); got != RawNonDirect {
		t.Errorf("confirm override: %s", got)
	}
	// A device only partly in the registry.
	small := newReg(t, RegistryOptions{MaxEntities: 1})
	zs, err := NewZ2M(Z2MConfig{}, small, &fakePublisher{})
	must(t, err)
	_ = zs.HandleMessage("zigbee2mqtt/bridge/devices", []byte("["+deviceWith("0x7", "Shed combo", rawLight, rawCover)+"]"), true)
	if got := rawReason(zs.CheckRawPublish("zigbee2mqtt/Shed combo/set", []byte(`{"state":"ON"}`))); got != RawPartial {
		t.Errorf("partial: %s", got)
	}
}

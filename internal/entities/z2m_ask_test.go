package entities

import (
	"testing"
	"time"
)

// newAskFixture is the device fixture with no pause between asks.
func newAskFixture(t *testing.T, policy *Policy, pub Publisher) (*Registry, *Z2M) {
	t.Helper()
	reg := newReg(t, RegistryOptions{Policy: policy})
	z, err := NewZ2M(Z2MConfig{}, reg, pub)
	if err != nil {
		t.Fatal(err)
	}
	z.ask.every = time.Millisecond
	return reg, z
}

// A gateway that has just started knows the devices and not their state:
// zigbee2mqtt does not retain it. Lights, switches and mains covers the
// owner may command are asked once; nothing else is.
func TestZ2MAsksForUnknownStateOnce(t *testing.T) {
	pub := &fakePublisher{}
	reg, z := newAskFixture(t, nil, pub)
	send(t, z, "zigbee2mqtt/bridge/devices", devicesFixture)

	got := pub.asks(t, 6)
	want := map[string]string{
		"zigbee2mqtt/Kitchen ceiling/get":       `{"state":""}`,
		"zigbee2mqtt/Desk lamp/get":             `{"state":""}`,
		"zigbee2mqtt/Hall switch/get":           `{"state_l1":"","state_l2":""}`,
		"zigbee2mqtt/Coffee plug/get":           `{"state":""}`,
		"zigbee2mqtt/Garage door/get":           `{"position":""}`,
		"zigbee2mqtt/Upstairs/Bedroom lamp/get": `{"state":""}`,
	}
	for topic, payload := range want {
		if got[topic] != payload {
			t.Errorf("%s: asked %q, want %q", topic, got[topic], payload)
		}
	}
	// Never the lock, the battery sensors or the disabled lamp.
	for topic := range got {
		if _, ok := want[topic]; !ok {
			t.Errorf("%s must not be asked", topic)
		}
	}
	if n := pub.count(); n != 0 {
		t.Errorf("%d commands were published", n)
	}

	// The answer is an ordinary state message.
	send(t, z, "zigbee2mqtt/Desk lamp", `{"state":"ON"}`)
	if e := mustGet(t, reg, "switch.desk_lamp"); e.State != "on" || !e.Available {
		t.Errorf("after the answer: %+v", e)
	}
	// The list again, a bridge that comes back: nobody is asked twice.
	send(t, z, "zigbee2mqtt/bridge/devices", devicesFixture)
	send(t, z, "zigbee2mqtt/bridge/state", `{"state":"online"}`)
	pub.asks(t, 6)
}

func TestZ2MDoesNotAskWhatItKnowsOrCannotReach(t *testing.T) {
	pub := &fakePublisher{}
	_, z := newAskFixture(t, nil, pub)
	// Retained state and availability arrive before the retained list.
	if err := z.HandleMessage("zigbee2mqtt/Desk lamp", []byte(`{"state":"OFF"}`), true); err != nil {
		t.Fatal(err)
	}
	if err := z.HandleMessage("zigbee2mqtt/Coffee plug/availability", []byte(`{"state":"offline"}`), true); err != nil {
		t.Fatal(err)
	}
	send(t, z, "zigbee2mqtt/bridge/devices", devicesFixture)
	got := pub.asks(t, 4)
	for _, topic := range []string{"zigbee2mqtt/Desk lamp/get", "zigbee2mqtt/Coffee plug/get"} {
		if _, ok := got[topic]; ok {
			t.Errorf("%s must not be asked", topic)
		}
	}
	// Back online: now it can answer, and is asked.
	send(t, z, "zigbee2mqtt/Coffee plug/availability", `{"state":"online"}`)
	if got := pub.asks(t, 5); got["zigbee2mqtt/Coffee plug/get"] != `{"state":""}` {
		t.Errorf("the plug that came back was not asked: %v", got)
	}
}

func TestZ2MAsksNothingWhenReadOnlyOrBridgeOffline(t *testing.T) {
	// Read-only: no Publisher, so nothing can be published at all.
	reg, z := newAskFixture(t, nil, nil)
	send(t, z, "zigbee2mqtt/bridge/devices", devicesFixture)
	if e := mustGet(t, reg, "light.kitchen_ceiling"); e.State != StateUnknown || !e.Available {
		t.Errorf("read-only: %+v", e)
	}

	pub := &fakePublisher{}
	_, z = newAskFixture(t, nil, pub)
	send(t, z, "zigbee2mqtt/bridge/state", `{"state":"offline"}`)
	send(t, z, "zigbee2mqtt/bridge/devices", devicesFixture)
	pub.asks(t, 0)
	send(t, z, "zigbee2mqtt/bridge/state", `{"state":"online"}`)
	pub.asks(t, 6)
}

func TestZ2MAsksOnlyWhatThePolicyLetsTheOwnerCommand(t *testing.T) {
	// Every entity but one switch is locked and not on the allow list.
	policy, err := NewPolicy(ControlConfig{Entities: map[string]EntityOverride{
		"light.kitchen_ceiling":       {Tier: TierLocked},
		"light.upstairs_bedroom_lamp": {Tier: TierLocked},
		"switch.hall_switch_l1":       {Tier: TierLocked},
		"switch.hall_switch_l2":       {Tier: TierLocked},
		"switch.coffee_plug":          {Tier: TierLocked},
		"cover.garage_door":           {Tier: TierLocked},
	}})
	if err != nil {
		t.Fatal(err)
	}
	pub := &fakePublisher{}
	reg, z := newAskFixture(t, policy, pub)
	send(t, z, "zigbee2mqtt/bridge/devices", devicesFixture)
	if e := mustGet(t, reg, "cover.garage_door"); e.Controllable {
		t.Fatalf("the locked cover is controllable: %+v", e)
	}
	got := pub.asks(t, 1)
	if got["zigbee2mqtt/Desk lamp/get"] != `{"state":""}` {
		t.Errorf("asked %v", got)
	}
}

func TestZ2MNeverAsksBatteryDevicesLocksOrWhatCannotAnswer(t *testing.T) {
	pub := &fakePublisher{}
	_, z := newAskFixture(t, nil, pub)
	stateOnly := `{"type":"switch","features":[{"type":"binary","name":"state","property":"state","access":3,"value_on":"ON","value_off":"OFF"}]}`
	battery := `{"type":"numeric","name":"battery","property":"battery","access":1,"unit":"%"}`
	blind := `{"type":"cover","features":[{"type":"enum","name":"state","property":"state","access":7,"values":["OPEN","CLOSE","STOP"]}]}`
	lock := `{"type":"lock","features":[{"type":"binary","name":"state","property":"state","access":7,"value_on":"LOCK","value_off":"UNLOCK"}]}`
	list := "[" +
		deviceWith("0x01", "No get bit", stateOnly) + "," +
		deviceWith("0x02", "Battery blind", blind, battery) + "," +
		`{"ieee_address":"0x03","type":"EndDevice","friendly_name":"Battery switch","power_source":"Battery","definition":{"exposes":[` + switchExpose("", "state") + `]}},` +
		deviceWith("0x04", "Door with a light", lock, switchExpose("", "state_light")) + "," +
		deviceWith("0x05", "Mains", switchExpose("", "state")) + "]"
	send(t, z, "zigbee2mqtt/bridge/devices", list)
	got := pub.asks(t, 1)
	if got["zigbee2mqtt/Mains/get"] != `{"state":""}` {
		t.Errorf("asked %v", got)
	}
}

// An ask that could not be sent (the broker is away) is made again when
// the device list next arrives.
func TestZ2MAsksAgainAfterAFailedPublish(t *testing.T) {
	pub := &fakePublisher{err: errf(CodeUnavailable, "the MQTT broker is not connected")}
	_, z := newAskFixture(t, nil, pub)
	send(t, z, "zigbee2mqtt/bridge/devices", devicesFixture)
	pub.asks(t, 0)
	deadline := time.Now().Add(5 * time.Second)
	for {
		z.ask.mu.Lock()
		idle := !z.ask.running && len(z.ask.asked) == 0
		z.ask.mu.Unlock()
		if idle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the failed asks were not forgotten")
		}
		time.Sleep(2 * time.Millisecond)
	}
	pub.fail(nil)
	send(t, z, "zigbee2mqtt/bridge/devices", devicesFixture)
	pub.asks(t, 6)
}

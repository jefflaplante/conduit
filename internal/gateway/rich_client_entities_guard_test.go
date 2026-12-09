package gateway

import (
	"fmt"
	"strings"
	"testing"

	"conduit/internal/config"
	"conduit/internal/entities"
	"conduit/internal/surface"
)

// Phase 0's raw MQTT actions, held to the entity tiers once home devices
// are on: every topic is exempt from approval here, so only the guard
// decides. Every device is synthetic.

const (
	onOffFeature = `{"type":"binary","name":"state","property":"state","access":7,"value_on":"ON","value_off":"OFF"}`
	lightExpose  = `{"type":"light","features":[` + onOffFeature + `]}`
	switchExp    = `{"type":"switch","features":[` + onOffFeature + `]}`
	lockExp      = `{"type":"lock","features":[{"type":"binary","name":"state","property":"state","access":7,"value_on":"LOCK","value_off":"UNLOCK"}]}`
	coverExp     = `{"type":"cover","features":[{"type":"enum","name":"state","property":"state","access":3,"values":["OPEN","CLOSE","STOP"]}]}`
	powerExp     = `{"type":"numeric","name":"power","property":"power","access":1,"unit":"W"}`
	energyExp    = `{"type":"numeric","name":"energy","property":"energy","access":1,"unit":"kWh"}`
	tempExp      = `{"type":"numeric","name":"temperature","property":"temperature","access":1,"unit":"°C"}`
	batteryExp   = `{"type":"numeric","name":"battery","property":"battery","access":1,"unit":"%"}`
)

func guardDevice(ieee, name string, exposes ...string) string {
	return fmt.Sprintf(`{"ieee_address":%q,"type":"Router","friendly_name":%q,"definition":{"exposes":[%s]}}`,
		ieee, name, strings.Join(exposes, ","))
}

// guardDevices: a metering plug, a switch with a temperature sensor, a
// light with a battery, a lock, a light and a lock in one device, a cover,
// and a device nothing is derived from.
var guardDevices = "[" + strings.Join([]string{
	guardDevice("0x00000000000000b1", "Coffee plug", switchExp, powerExp, energyExp),
	guardDevice("0x00000000000000b2", "Hall switch", switchExp, tempExp),
	guardDevice("0x00000000000000b3", "Porch light", lightExpose, batteryExp),
	guardDevice("0x00000000000000b4", "Front door", lockExp),
	guardDevice("0x00000000000000b5", "Gate combo", lightExpose, lockExp),
	guardDevice("0x00000000000000b6", "Garage door", coverExp),
	guardDevice("0x00000000000000b7", "Bare thing"),
}, ",") + "]"

type guardCase struct {
	action, topic string
	published     bool
}

// newGuardHarness is the tap harness with home devices (zigbee2mqtt,
// locks on the allow list so a lock is controllable and still refused
// for its tier), a canvas with one action per case, and every topic
// exempt. The device list is sent only when devices is true.
func newGuardHarness(t *testing.T, publish, devices bool, cases []guardCase) (*tapHarness, *homeEntities) {
	t.Helper()
	h := newTapHarness(t)
	h.mqtt.mu.Lock()
	h.mqtt.st.ApprovalExemptTopics = []string{"#"}
	h.mqtt.mu.Unlock()
	var pub entities.Publisher
	if publish {
		pub = entityPublisher{svc: h.mqtt}
	}
	hc := config.HomeConfig{Enabled: true, Zigbee2MQTT: &entities.Z2MConfig{},
		Control: entities.ControlConfig{Allow: []string{"lock.front_door", "lock.gate_combo"}}}
	he, err := newHomeEntities(hc, pub, h.gw.logger, h.gw.auditEntityEvent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(he.reg.Close)
	if devices {
		he.handleMessage("zigbee2mqtt/bridge/devices", []byte(guardDevices), true)
	}
	h.gw.actionMQTT.guard = he.mqttGuard

	kids := []interface{}{}
	for _, c := range cases {
		kids = append(kids, map[string]interface{}{"type": "action", "action_id": c.action, "label": c.action,
			"mqtt": map[string]interface{}{"topic": c.topic, "payload": `{"state":"ON"}`}})
	}
	if _, err := h.gw.surface.Apply(h.key, &surface.Op{Op: surface.OpCanvasSet,
		Canvas: &surface.Canvas{Root: surface.Node{"type": "stack", "children": kids}}}); err != nil {
		t.Fatal(err)
	}
	return h, he
}

// tapCases taps each case once and checks the answer, the publish and the
// refusal text; it returns how many were refused.
func tapCases(t *testing.T, h *tapHarness, cases []guardCase) int {
	t.Helper()
	c := h.owner()
	refused := 0
	for _, tc := range cases {
		before := len(h.mqtt.published())
		h.tap(c, tc.action)
		msg := waitFrame(t, c)
		got := len(h.mqtt.published()) - before
		if tc.published {
			if msg["type"] != "surface_ack" || got != 1 {
				t.Errorf("%s (%s): %v, %d published; want published", tc.action, tc.topic, msg, got)
			}
			continue
		}
		refused++
		if msg["type"] != "error_response" || msg["code"] != "mqtt_refused" || got != 0 {
			t.Errorf("%s (%s): %v, %d published; want refused", tc.action, tc.topic, msg, got)
		}
		if text, _ := msg["message"].(string); !strings.Contains(text, "use the device's own control") {
			t.Errorf("%s: refusal text %q", tc.action, msg["message"])
		}
	}
	return refused
}

func TestDirectPublishGuard(t *testing.T) {
	cases := []guardCase{
		{"plug", "zigbee2mqtt/Coffee plug/set", true},            // switch + power/energy sensors
		{"plug_attr", "zigbee2mqtt/Coffee plug/set/state", true}, // one attribute
		{"hall", "zigbee2mqtt/Hall switch/set", true},            // switch + temperature sensor
		{"porch", "zigbee2mqtt/Porch light/set", true},           // light + battery
		{"front", "zigbee2mqtt/Front door/set", false},           // lock (allowed, still locked tier)
		{"combo", "zigbee2mqtt/Gate combo/set", false},           // a light and a lock in one device
		{"garage", "zigbee2mqtt/Garage door/set", false},         // cover: confirm
		{"bare", "zigbee2mqtt/Bare thing/set", false},            // nothing derived from it
		{"unknown", "zigbee2mqtt/Not announced/set", false},      // not in the device list
		{"permit_join", "zigbee2mqtt/bridge/request/permit_join", false},
		{"remove", "zigbee2mqtt/bridge/request/device/remove", false},
		{"bridge", "zigbee2mqtt/bridge", false},
		{"base", "zigbee2mqtt", false},
		{"state", "zigbee2mqtt/Porch light", false},              // forges state
		{"avail", "zigbee2mqtt/Coffee plug/availability", false}, // forges availability
		{"pending", "zigbee2mqtt/Not announced", false},          // state kept for a later device
		{"get", "zigbee2mqtt/Coffee plug/get", false},
		{"other", "home/office/lamp/set", true}, // outside the base topic
	}
	h, _ := newGuardHarness(t, true, true, cases)
	refused := tapCases(t, h, cases)
	var audited int
	for _, r := range h.audit.records() {
		if strings.HasPrefix(r.Purpose, "result=mqtt_refused ") && r.Class == "home.mqtt.publish" {
			audited++
		}
	}
	if audited != refused {
		t.Errorf("%d refusals audited, want %d", audited, refused)
	}
	if n := h.turns(t); n != 0 {
		t.Errorf("%d turns", n)
	}
}

// Before the first device list nothing under the base topic is known, so
// nothing under it is published; once the list arrives a direct device is.
func TestDirectPublishGuardBeforeTheDeviceList(t *testing.T) {
	cases := []guardCase{{"plug", "zigbee2mqtt/Coffee plug/set", false}, {"other", "home/office/lamp/set", true}}
	h, he := newGuardHarness(t, true, false, cases)
	tapCases(t, h, cases)
	he.handleMessage("zigbee2mqtt/bridge/devices", []byte(guardDevices), true)
	tapCases(t, h, []guardCase{{"plug", "zigbee2mqtt/Coffee plug/set", true}})
}

// With publishing off for entities (read-only), no device is controllable,
// so a raw publish to a known device's set topic is refused too.
func TestDirectPublishGuardReadOnly(t *testing.T) {
	cases := []guardCase{{"plug", "zigbee2mqtt/Coffee plug/set", false}, {"other", "home/office/lamp/set", true}}
	h, _ := newGuardHarness(t, false, true, cases)
	tapCases(t, h, cases)
}

// A device only partly in the registry (the registry was full) cannot be
// judged, so its set topic is refused.
func TestDirectPublishGuardPartialRegistry(t *testing.T) {
	reg := entities.NewRegistry(entities.RegistryOptions{MaxEntities: 1})
	t.Cleanup(reg.Close)
	pub := entityPublisher{svc: &fakeMQTT{}}
	z, err := entities.NewZ2M(entities.Z2MConfig{}, reg, pub)
	if err != nil {
		t.Fatal(err)
	}
	_ = z.HandleMessage("zigbee2mqtt/bridge/devices", []byte("["+guardDevice("0x1", "Gate combo", lightExpose, lockExp)+"]"), true)
	if total, _, _ := reg.Counts(); total != 1 {
		t.Fatalf("fixture: %d entities", total)
	}
	he := &homeEntities{z2m: z}
	if err := he.mqttGuard("zigbee2mqtt/Gate combo/set"); err == nil || !strings.Contains(err.Error(), "not in the registry") {
		t.Errorf("partly registered device: %v", err)
	}
}

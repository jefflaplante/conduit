package gateway

import (
	"fmt"
	"strings"
	"testing"
	"time"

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
	contactExp   = `{"type":"binary","name":"contact","property":"contact","access":1,"value_on":false,"value_off":true}`
	triggerExp   = `{"type":"binary","name":"trigger","property":"trigger","access":2,"value_on":true,"value_off":false}`
	climateExp   = `{"type":"climate","features":[{"type":"numeric","name":"occupied_heating_setpoint","property":"occupied_heating_setpoint","access":7}]}`
	lockROExp    = `{"type":"lock","features":[{"type":"binary","name":"state","property":"state","access":1,"value_on":"LOCK","value_off":"UNLOCK"}]}`
	powerOnExp   = `{"type":"enum","name":"power_on_behavior","property":"power_on_behavior","access":7,"values":["off","on"]}`
)

func guardDevice(ieee, name string, exposes ...string) string {
	return fmt.Sprintf(`{"ieee_address":%q,"type":"Router","friendly_name":%q,"definition":{"exposes":[%s]}}`,
		ieee, name, strings.Join(exposes, ","))
}

// guardDevices: a metering plug, a switch with a temperature sensor, a
// light with a battery, a lock, a light and a lock in one device, a cover,
// a device nothing is derived from, and the controls the entity model
// does not map (a garage opener's trigger, a thermostat, a lock whose
// state is read-only, a light's power-on behaviour).
var guardDevices = "[" + strings.Join([]string{
	guardDevice("0x00000000000000b1", "Coffee plug", switchExp, powerExp, energyExp),
	guardDevice("0x00000000000000b2", "Hall switch", switchExp, tempExp),
	guardDevice("0x00000000000000b3", "Porch light", lightExpose, batteryExp, powerOnExp),
	guardDevice("0x00000000000000b4", "Front door", lockExp),
	guardDevice("0x00000000000000b5", "Gate combo", lightExpose, lockExp),
	guardDevice("0x00000000000000b6", "Garage door", coverExp),
	guardDevice("0x00000000000000b7", "Bare thing"),
	guardDevice("0x00000000000000b8", "Garage opener", contactExp, triggerExp),
	guardDevice("0x00000000000000b9", "Hall thermostat", climateExp, tempExp, batteryExp),
	guardDevice("0x00000000000000ba", "Side door", lockROExp),
}, ",") + "]"

// guardCase is one action; result is the audit result= of a refusal
// ("" when it is published).
type guardCase struct {
	action, topic, payload string
	result                 string
}

func (c guardCase) published() bool { return c.result == "" }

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
			"mqtt": map[string]interface{}{"topic": c.topic, "payload": c.payload}})
	}
	if _, err := h.gw.surface.Apply(h.key, &surface.Op{Op: surface.OpCanvasSet,
		Canvas: &surface.Canvas{Root: surface.Node{"type": "stack", "children": kids}}}); err != nil {
		t.Fatal(err)
	}
	return h, he
}

// tapCases taps each case once and checks the answer, the publish, the
// refusal text and the audit record's result.
func tapCases(t *testing.T, h *tapHarness, cases []guardCase) {
	t.Helper()
	c := h.owner()
	for _, tc := range cases {
		before, recs := len(h.mqtt.published()), len(h.audit.records())
		h.tap(c, tc.action)
		msg := waitFrame(t, c)
		got := len(h.mqtt.published()) - before
		if tc.published() {
			if msg["type"] != "surface_ack" || got != 1 {
				t.Errorf("%s (%s %s): %v, %d published; want published", tc.action, tc.topic, tc.payload, msg, got)
			}
			continue
		}
		if msg["type"] != "error_response" || msg["code"] != "mqtt_refused" || got != 0 {
			t.Errorf("%s (%s %s): %v, %d published; want refused", tc.action, tc.topic, tc.payload, msg, got)
		}
		if text, _ := msg["message"].(string); !strings.Contains(text, "use the device's own control") || strings.Contains(text, "guard_") {
			t.Errorf("%s: refusal text %q", tc.action, msg["message"])
		}
		all := h.audit.records()
		if len(all) != recs+1 || !strings.HasPrefix(all[len(all)-1].Purpose, "result="+tc.result+" ") || all[len(all)-1].Class != "home.mqtt.publish" {
			t.Errorf("%s: audit %+v, want result=%s", tc.action, all[recs:], tc.result)
		}
	}
}

const on = `{"state":"ON"}`

func TestDirectPublishGuard(t *testing.T) {
	cases := []guardCase{
		{"plug", "zigbee2mqtt/Coffee plug/set", `{"state":"OFF"}`, ""}, // switch + power/energy sensors
		{"plug_attr", "zigbee2mqtt/Coffee plug/set/state", "ON", ""},   // one attribute, bare value
		{"hall", "zigbee2mqtt/Hall switch/set", on, ""},                // switch + temperature sensor
		{"porch", "zigbee2mqtt/Porch light/set", on, ""},               // light + battery
		{"porch_fade", "zigbee2mqtt/Porch light/set", `{"state":"ON","transition":1}`, ""},
		{"porch_pob", "zigbee2mqtt/Porch light/set", `{"state":"ON","power_on_behavior":"on"}`, "guard_unmapped_key"},
		{"porch_attr", "zigbee2mqtt/Porch light/set/power_on_behavior", "on", "guard_unmapped_key"},
		{"porch_deep", "zigbee2mqtt/Porch light/set/state/extra", "ON", "guard_unmapped_key"},
		{"porch_text", "zigbee2mqtt/Porch light/set", "ON", "guard_invalid_payload"},
		{"opener", "zigbee2mqtt/Garage opener/set", `{"trigger":true}`, "guard_no_commandable"},
		{"opener_attr", "zigbee2mqtt/Garage opener/set/trigger", "true", "guard_no_commandable"},
		{"thermostat", "zigbee2mqtt/Hall thermostat/set", `{"occupied_heating_setpoint":30}`, "guard_no_commandable"},
		{"side", "zigbee2mqtt/Side door/set", `{"state":"UNLOCK"}`, "guard_non_direct"}, // lock with a read-only state
		{"front", "zigbee2mqtt/Front door/set", `{"state":"UNLOCK"}`, "guard_non_direct"},
		{"combo", "zigbee2mqtt/Gate combo/set", on, "guard_non_direct"}, // a light and a lock in one device
		{"garage", "zigbee2mqtt/Garage door/set", `{"state":"OPEN"}`, "guard_non_direct"},
		{"bare", "zigbee2mqtt/Bare thing/set", on, "guard_unknown_device"},
		{"unknown", "zigbee2mqtt/Not announced/set", on, "guard_unknown_device"},
		{"permit_join", "zigbee2mqtt/bridge/request/permit_join", `{"value":true}`, "guard_bridge"},
		{"remove", "zigbee2mqtt/bridge/request/device/remove", `{"id":"x"}`, "guard_bridge"},
		{"base", "zigbee2mqtt", on, "guard_unknown_device"},
		{"state", "zigbee2mqtt/Porch light", on, "guard_not_set_topic"},
		{"avail", "zigbee2mqtt/Coffee plug/availability", "online", "guard_not_set_topic"},
		{"pending", "zigbee2mqtt/Not announced", on, "guard_unknown_device"},
		{"get", "zigbee2mqtt/Coffee plug/get", `{"state":""}`, "guard_not_set_topic"},
		{"other", "home/office/lamp/set", on, ""}, // outside the base topic
	}
	h, _ := newGuardHarness(t, true, true, cases)
	tapCases(t, h, cases)
	if n := h.turns(t); n != 0 {
		t.Errorf("%d turns", n)
	}
}

// Before the first device list nothing under the base topic is known, so
// nothing under it is published; once the list arrives a direct device is.
func TestDirectPublishGuardBeforeTheDeviceList(t *testing.T) {
	cases := []guardCase{{"plug", "zigbee2mqtt/Coffee plug/set", on, "guard_no_device_list"}, {"other", "home/office/lamp/set", on, ""}}
	h, he := newGuardHarness(t, true, false, cases)
	tapCases(t, h, cases)
	he.handleMessage("zigbee2mqtt/bridge/devices", []byte(guardDevices), true)
	tapCases(t, h, []guardCase{{"plug", "zigbee2mqtt/Coffee plug/set", on, ""}})
}

// With publishing off for entities (read-only), no device is controllable,
// so a raw publish to a known device's set topic is refused too.
func TestDirectPublishGuardReadOnly(t *testing.T) {
	cases := []guardCase{{"plug", "zigbee2mqtt/Coffee plug/set", on, "guard_not_controllable"}, {"other", "home/office/lamp/set", on, ""}}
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
	if err := he.mqttGuard("zigbee2mqtt/Gate combo/set", []byte(on)); err == nil || !strings.HasPrefix(err.Error(), "guard_partial_registry") {
		t.Errorf("partly registered device: %v", err)
	}
}

// The source's asks for state go out through the gateway's publisher: to
// <base>/<name>/get of mains devices only, never retained, at QoS 1 or
// more; and with publishing off (read-only) nothing is asked at all.
func TestZigbeeStateIsAskedThroughTheGatewayPublisher(t *testing.T) {
	asked := func(h *tapHarness, want int) map[string]fakePublish {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			h.mqtt.mu.Lock()
			n := len(h.mqtt.asks)
			h.mqtt.mu.Unlock()
			if n >= want || time.Now().After(deadline) {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond)
		h.mqtt.mu.Lock()
		defer h.mqtt.mu.Unlock()
		out := map[string]fakePublish{}
		for _, a := range h.mqtt.asks {
			out[a.topic] = a
		}
		return out
	}
	h, _ := newGuardHarness(t, true, true, nil)
	got := asked(h, 2)
	// The plug and the hall switch; not the battery light, the locks, the
	// device with a lock on it or the sensors.
	for _, topic := range []string{"zigbee2mqtt/Coffee plug/get", "zigbee2mqtt/Hall switch/get"} {
		a, ok := got[topic]
		if !ok || a.retained || a.qos < 1 || a.payload != `{"state":""}` {
			t.Errorf("%s: %+v (asked %v)", topic, a, ok)
		}
	}
	for topic := range got {
		for _, never := range []string{"Porch light", "Front door", "Gate combo", "Side door", "Hall thermostat", "Garage opener"} {
			if strings.Contains(topic, never) {
				t.Errorf("%s must not be asked", topic)
			}
		}
	}

	ro, _ := newGuardHarness(t, false, true, nil)
	if got := asked(ro, 0); len(got) != 0 {
		t.Errorf("read-only: asked %v", got)
	}
}

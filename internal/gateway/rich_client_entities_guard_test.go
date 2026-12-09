package gateway

import (
	"strings"
	"testing"

	"conduit/internal/config"
	"conduit/internal/entities"
	"conduit/internal/surface"
)

// Phase 0's raw MQTT actions, held to the entity tiers once home devices
// are on: every topic is exempt from approval here, so only the guard
// decides.

type guardCase struct {
	action, topic string
	published     bool
}

func newGuardHarness(t *testing.T, publish bool, cases []guardCase) *tapHarness {
	t.Helper()
	h := newTapHarness(t)
	h.mqtt.mu.Lock()
	h.mqtt.st.ApprovalExemptTopics = []string{"#"}
	h.mqtt.mu.Unlock()
	var pub entities.Publisher
	if publish {
		pub = entityPublisher{svc: h.mqtt}
	}
	he, err := newHomeEntities(config.HomeConfig{Enabled: true, Zigbee2MQTT: &entities.Z2MConfig{}}, pub, h.gw.logger, h.gw.auditEntityEvent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(he.reg.Close)
	he.handleMessage("zigbee2mqtt/bridge/devices", []byte(entityDevicesJSON), true)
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
	return h
}

func TestDirectPublishGuard(t *testing.T) {
	cases := []guardCase{
		{"permit_join", "zigbee2mqtt/bridge/request/permit_join", false},
		{"remove", "zigbee2mqtt/bridge/request/device/remove", false},
		{"bridge", "zigbee2mqtt/bridge", false},
		{"lamp", "zigbee2mqtt/Desk lamp/set", true},            // switch: direct and controllable
		{"lamp_attr", "zigbee2mqtt/Desk lamp/set/state", true}, // the same device, one attribute
		{"ceiling", "zigbee2mqtt/Kitchen ceiling/set", true},   // light: direct
		{"garage", "zigbee2mqtt/Garage door/set", false},       // cover: confirm
		{"front", "zigbee2mqtt/Front door/set/state", false},   // lock: locked
		{"forge", "zigbee2mqtt/Kitchen ceiling", false},        // the device's own state topic
		{"forge_avail", "zigbee2mqtt/Desk lamp/availability", false},
		{"unknown", "zigbee2mqtt/Not announced/set", true}, // a device zigbee2mqtt has not announced
		{"other", "home/office/lamp/set", true},            // outside the base topic
	}
	h := newGuardHarness(t, true, cases)
	c := h.owner()
	for _, tc := range cases {
		before := len(h.mqtt.published())
		h.tap(c, tc.action)
		msg := waitFrame(t, c)
		got := len(h.mqtt.published()) - before
		if tc.published {
			if msg["type"] != "surface_ack" || got != 1 {
				t.Errorf("%s (%s): %v, %d published", tc.action, tc.topic, msg, got)
			}
			continue
		}
		if msg["type"] != "error_response" || msg["code"] != "mqtt_refused" || got != 0 {
			t.Errorf("%s (%s): %v, %d published", tc.action, tc.topic, msg, got)
		}
		if text, _ := msg["message"].(string); !strings.Contains(text, "use the device's own control") {
			t.Errorf("%s: refusal text %q", tc.action, msg["message"])
		}
	}
	var refused int
	for _, r := range h.audit.records() {
		if strings.HasPrefix(r.Purpose, "result=mqtt_refused ") && r.Class == "home.mqtt.publish" {
			refused++
		}
	}
	if refused != 7 {
		t.Errorf("%d refusals audited, want 7", refused)
	}
	if n := h.turns(t); n != 0 {
		t.Errorf("%d turns", n)
	}
}

// With publishing off for entities (read-only), no device is controllable,
// so a raw publish to a known device's set topic is refused too.
func TestDirectPublishGuardReadOnly(t *testing.T) {
	cases := []guardCase{{"lamp", "zigbee2mqtt/Desk lamp/set", false}, {"other", "home/office/lamp/set", true}}
	h := newGuardHarness(t, false, cases)
	c := h.owner()
	h.tap(c, "lamp")
	wantError(t, c, "mqtt_refused")
	h.tap(c, "other")
	wantAck(t, c, "other")
}

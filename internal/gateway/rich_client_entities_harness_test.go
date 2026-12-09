package gateway

import (
	"context"
	"encoding/json"
	"log/slog"
	"sort"
	"sync"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/entities"
	"conduit/internal/policy"
	"conduit/internal/protocol"
	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

// Test harness for rich_client_entities_test.go. Every device name and
// topic is synthetic.

const entityDevicesJSON = `[
 {"ieee_address":"0x00000000000000a1","type":"Router","friendly_name":"Kitchen ceiling",
  "definition":{"exposes":[{"type":"light","features":[
   {"type":"binary","name":"state","property":"state","access":7,"value_on":"ON","value_off":"OFF","value_toggle":"TOGGLE"},
   {"type":"numeric","name":"brightness","property":"brightness","access":7,"value_min":0,"value_max":254}]}]}},
 {"ieee_address":"0x00000000000000a2","type":"Router","friendly_name":"Desk lamp",
  "definition":{"exposes":[{"type":"switch","features":[
   {"type":"binary","name":"state","property":"state","access":7,"value_on":"ON","value_off":"OFF"}]}]}},
 {"ieee_address":"0x00000000000000a7","type":"Router","friendly_name":"Garage door",
  "definition":{"exposes":[{"type":"cover","features":[
   {"type":"enum","name":"state","property":"state","access":3,"values":["OPEN","CLOSE","STOP"]},
   {"type":"numeric","name":"position","property":"position","access":7,"value_min":0,"value_max":100}]}]}},
 {"ieee_address":"0x00000000000000a8","type":"EndDevice","friendly_name":"Front door",
  "definition":{"exposes":[{"type":"lock","features":[
   {"type":"binary","name":"state","property":"state","access":7,"value_on":"LOCK","value_off":"UNLOCK"}]}]}}
]`

// alarmCode is the synthetic code the fake alarm accepts.
const alarmCode = "QZXW-7731"

// fakeAlarm is a source with one alarm panel; it accepts alarmCode.
type fakeAlarm struct {
	mu       sync.Mutex
	disarmed int
}

func (a *fakeAlarm) Name() string { return "test_alarm" }

func (a *fakeAlarm) Execute(ctx context.Context, _ entities.Entity, c entities.Command) error {
	code, _ := entities.CodeFromContext(ctx)
	if c.Action == entities.ActionDisarm && code.Reveal() != alarmCode {
		return entities.ErrWrongCode
	}
	a.mu.Lock()
	a.disarmed++
	a.mu.Unlock()
	return nil
}

func (a *fakeAlarm) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.disarmed
}

type entityHarness struct {
	gw    *Gateway
	h     *homeEntities
	key   string // session with the canvas
	other string // a second session
	mqtt  *fakeMQTT
	audit *memPolicyRecorder
	logs  *syncBuffer
	alarm *fakeAlarm
}

// newEntityHarness builds a gateway with home devices on (publishing as
// configured), a session whose canvas shows the light, the garage door,
// the lock, the alarm and the water sensor, a second session showing
// nothing, and a home tile with the desk lamp. The pusher's loop is not
// started: tests tick it.
func newEntityHarness(t *testing.T, publishAllowed bool) *entityHarness {
	t.Helper()
	gw, store, _ := newTestGatewayWithRouter(t)
	logs := &syncBuffer{}
	gw.logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	hub := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	hub.SetDeliverer(gw.deliverSurfaceOp)
	hub.SetHomeDeliverer(gw.deliverHomeOp)
	gw.surface = hub

	fake := &fakeMQTT{st: types.MQTTServiceStatus{Connected: true, PublishAllowed: publishAllowed, QoS: 1}}
	gw.actionMQTT.svc = fake
	rec := &memPolicyRecorder{}
	gw.actionMQTT.audit = policy.New(config.ToolPolicyConfig{}.Resolve(nil), rec)

	var pub entities.Publisher
	if publishAllowed {
		pub = entityPublisher{svc: fake}
	}
	hc := config.HomeConfig{
		Enabled:     true,
		Zigbee2MQTT: &entities.Z2MConfig{},
		Mappings:    []entities.MappingConfig{{ID: "sensor.water_flow", Name: "Water flow", Topic: "acme/water/state", Path: "flow", Unit: "L/min"}},
		Control:     entities.ControlConfig{Allow: []string{"lock.front_door", "alarm_control_panel.house"}},
	}
	h, err := newHomeEntities(hc, pub, gw.logger, gw.auditEntityEvent)
	if err != nil {
		t.Fatal(err)
	}
	h.push = newEntityPusher(gw, h.reg)
	h.unsubscribe = h.reg.Subscribe(h.push.onChange)
	h.startSweep()
	gw.homeEntities = h
	t.Cleanup(h.stop)

	alarm := &fakeAlarm{}
	if err := h.reg.Register(alarm, 0); err != nil {
		t.Fatal(err)
	}
	if err := h.reg.Apply("test_alarm", []entities.Entity{{ID: "alarm_control_panel.house", Name: "House alarm",
		State: "armed_away", Available: true, Controllable: true, Capabilities: []string{entities.CapArm}, Identity: "test:alarm"}}, nil); err != nil {
		t.Fatal(err)
	}
	h.handleMessage("zigbee2mqtt/bridge/devices", []byte(entityDevicesJSON), true)
	h.handleMessage("zigbee2mqtt/Kitchen ceiling", []byte(`{"state":"OFF"}`), true)
	h.handleMessage("zigbee2mqtt/Desk lamp", []byte(`{"state":"OFF"}`), true)
	h.handleMessage("zigbee2mqtt/Garage door", []byte(`{"state":"CLOSE","position":0}`), true)
	h.handleMessage("zigbee2mqtt/Front door", []byte(`{"state":"LOCK"}`), true)
	h.handleMessage("acme/water/state", []byte(`{"flow":3}`), true)

	sess, err := store.GetOrCreateSession("user1", "ws_entities")
	if err != nil {
		t.Fatal(err)
	}
	other, err := store.GetOrCreateSession("user1", "ws_entities_other")
	if err != nil {
		t.Fatal(err)
	}
	eh := &entityHarness{gw: gw, h: h, key: sess.Key, other: other.Key, mqtt: fake, audit: rec, logs: logs, alarm: alarm}
	eh.setCanvas(t, eh.key, "light.kitchen_ceiling", "cover.garage_door", "lock.front_door", "alarm_control_panel.house", "sensor.water_flow")
	if _, err := hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "lamp", Root: entityRoot("switch.desk_lamp")}}); err != nil {
		t.Fatal(err)
	}
	return eh
}

func entityRoot(ids ...string) surface.Node {
	kids := []interface{}{}
	for _, id := range ids {
		kids = append(kids, map[string]interface{}{"type": "entity", "entity": id})
	}
	return surface.Node{"type": "stack", "children": kids}
}

func (eh *entityHarness) setCanvas(t *testing.T, key string, ids ...string) {
	t.Helper()
	if _, err := eh.gw.surface.Apply(key, &surface.Op{Op: surface.OpCanvasSet, Canvas: &surface.Canvas{Root: entityRoot(ids...)}}); err != nil {
		t.Fatal(err)
	}
}

// client connects an owner rich client with the surface, home and
// entities capabilities, watching session key.
func (eh *entityHarness) client(t *testing.T, id, key string) *Client {
	t.Helper()
	c := newTestWSClient(id)
	c.Send = make(chan []byte, 64)
	c.setSurfaceCapable(true)
	c.setHomeCapable(true)
	if key != "" {
		c.SetSessionKey(key)
	}
	eh.gw.ws.ClientMu.Lock()
	eh.gw.ws.Clients[c.ID] = c
	eh.gw.ws.ClientMu.Unlock()
	eh.gw.helloEntities(c, true)
	return c
}

// entityFrame ticks the pusher until c receives an entity_state frame,
// skipping other frames.
func (eh *entityHarness) entityFrame(t *testing.T, c *Client) map[string]interface{} {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		eh.h.push.tick()
		for {
			select {
			case data := <-c.Send:
				var m map[string]interface{}
				if err := json.Unmarshal(data, &m); err != nil {
					t.Fatal(err)
				}
				if m["type"] == "entity_state" {
					return m
				}
				continue
			default:
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no entity_state frame")
	return nil
}

// noEntityFrame ticks for a while and fails on any entity_state to c.
func (eh *entityHarness) noEntityFrame(t *testing.T, c *Client) {
	t.Helper()
	for i := 0; i < 8; i++ {
		eh.h.push.tick()
		time.Sleep(10 * time.Millisecond)
	}
	for {
		select {
		case data := <-c.Send:
			var m map[string]interface{}
			_ = json.Unmarshal(data, &m)
			if m["type"] == "entity_state" {
				t.Fatalf("unexpected entity_state: %s", data)
			}
		default:
			return
		}
	}
}

// waitPending waits until the registry has handed the pusher the view of
// id with this state.
func (eh *entityHarness) waitPending(t *testing.T, id, state string) {
	t.Helper()
	eh.waitPendingFn(t, id, func(e entities.Entity) bool { return e.State == state })
}

// waitPendingFn waits until the pending view of id satisfies ok.
func (eh *entityHarness) waitPendingFn(t *testing.T, id string, ok func(entities.Entity) bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		eh.h.push.mu.Lock()
		e, held := eh.h.push.pending[id]
		eh.h.push.mu.Unlock()
		if held && ok(e) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("the expected view of %s never reached the pusher", id)
}

func frameEntities(m map[string]interface{}) map[string]map[string]interface{} {
	out := map[string]map[string]interface{}{}
	list, _ := m["entities"].([]interface{})
	for _, x := range list {
		e, _ := x.(map[string]interface{})
		id, _ := e["id"].(string)
		out[id] = e
	}
	return out
}

func frameIDs(m map[string]interface{}) []string {
	var ids []string
	for id := range frameEntities(m) {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func entityCmd(reqID, entity, action, value, token, code string) *protocol.EntityCommand {
	m := &protocol.EntityCommand{
		BaseMessage: protocol.BaseMessage{Type: protocol.TypeEntityCommand},
		RequestID:   reqID, Entity: entity, Action: action, ConfirmToken: entities.NewSecret(token), Code: entities.NewSecret(code),
	}
	if value != "" {
		m.Value = json.RawMessage(value)
	}
	return m
}

// command sends one entity_command and returns its entity_result.
func (eh *entityHarness) command(t *testing.T, c *Client, m *protocol.EntityCommand) map[string]interface{} {
	t.Helper()
	eh.gw.handleEntityCommand(c, m)
	deadline := time.After(3 * time.Second)
	for {
		select {
		case data := <-c.Send:
			var r map[string]interface{}
			if err := json.Unmarshal(data, &r); err != nil {
				t.Fatal(err)
			}
			if r["type"] == "entity_result" {
				return r
			}
		case <-deadline:
			t.Fatal("no entity_result")
			return nil
		}
	}
}

func wantEntityResult(t *testing.T, r map[string]interface{}, reqID, entity, code string) {
	t.Helper()
	if r["request_id"] != reqID || r["entity"] != entity {
		t.Fatalf("result %v does not echo %s/%s", r, reqID, entity)
	}
	if code == "ok" {
		if r["ok"] != true {
			t.Fatalf("result %v, want ok", r)
		}
		return
	}
	if r["ok"] != false || r["code"] != code {
		t.Fatalf("result %v, want code %s", r, code)
	}
}

func (eh *entityHarness) setPolicy(classes map[string]policy.Decision) {
	eh.gw.actionMQTT.audit = policy.New(policy.Config{Mode: policy.ModeShadow, Default: policy.Allow, Classes: classes}, eh.audit)
}

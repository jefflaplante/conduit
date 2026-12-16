package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/policy"
	"conduit/internal/protocol"
	"conduit/internal/ratelimit"
	"conduit/internal/sessions"
	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

// Test harness for rich_client_action_mqtt_test.go.

// fakeMQTT stands in for the MQTT service the tool and the direct path
// share.
type fakeMQTT struct {
	mu   sync.Mutex
	st   types.MQTTServiceStatus
	err  error
	pubs []fakePublish
	asks []fakePublish
}

type fakePublish struct {
	topic    string
	payload  string
	qos      byte
	retained bool
}

func (f *fakeMQTT) Status() types.MQTTServiceStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.st
}

func (f *fakeMQTT) Publish(_ context.Context, topic string, payload []byte, qos byte, retained bool) (*types.MQTTPublishResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	// The zigbee2mqtt source's own asks for state (<base>/<name>/get) leave
	// on a goroutine of their own: kept apart, so pubs is what was tapped.
	if strings.HasSuffix(topic, "/get") {
		f.asks = append(f.asks, fakePublish{topic: topic, payload: string(payload), qos: qos, retained: retained})
		return &types.MQTTPublishResult{Topic: topic, QoS: qos, Retained: retained, PayloadSize: len(payload), BrokerAck: qos > 0}, nil
	}
	f.pubs = append(f.pubs, fakePublish{topic: topic, payload: string(payload), qos: qos, retained: retained})
	return &types.MQTTPublishResult{Topic: topic, QoS: qos, Retained: retained, PayloadSize: len(payload), BrokerAck: qos > 0}, nil
}

func (f *fakeMQTT) published() []fakePublish {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakePublish(nil), f.pubs...)
}

func (f *fakeMQTT) set(mut func(*types.MQTTServiceStatus)) {
	f.mu.Lock()
	mut(&f.st)
	f.mu.Unlock()
}

func (f *fakeMQTT) Recent(int) []types.MQTTEvent                        { return nil }
func (f *fakeMQTT) RecentForTopic(string, int) []types.MQTTEvent        { return nil }
func (f *fakeMQTT) RecentMatching(string, int) []types.MQTTEvent        { return nil }
func (f *fakeMQTT) Topics() []types.MQTTTopicSummary                    { return nil }
func (f *fakeMQTT) Devices() []types.MQTTDevice                         { return nil }
func (f *fakeMQTT) RetainedByPrefix(string) []types.MQTTRetainedMessage { return nil }
func (f *fakeMQTT) RetainedPrefixes() []string                          { return nil }

type memPolicyRecorder struct {
	mu   sync.Mutex
	recs []policy.Record
}

func (m *memPolicyRecorder) Record(r policy.Record) {
	m.mu.Lock()
	m.recs = append(m.recs, r)
	m.mu.Unlock()
}

func (m *memPolicyRecorder) records() []policy.Record {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]policy.Record(nil), m.recs...)
}

const (
	lampTopic = "home/office/lamp/set"
	fanTopic  = "home/office/fan/set"
	deskTopic = "Home/Office/Desk/set" // mixed case: the audit must keep it
)

type tapHarness struct {
	gw    *Gateway
	store *sessions.Store
	key   string
	mqtt  *fakeMQTT
	audit *memPolicyRecorder
}

// newTapHarness builds a gateway with a session whose canvas has these
// buttons: "lamp" and "lamp_on" (direct publishes to one exempt topic),
// "desk" (another exempt topic), "fan" (a topic that needs approval) and
// "ask" (no MQTT). The turn path is
// made observable without a model: the message semaphore never has room,
// so a tap that becomes a turn lands in the ingest DLQ.
func newTapHarness(t *testing.T) *tapHarness {
	t.Helper()
	gw, store, _ := newTestGatewayWithRouter(t)
	gw.ws.MsgSemaphore = make(chan struct{})
	hub := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	gw.surface = hub
	sess, err := store.GetOrCreateSession("user1", "ws_test")
	if err != nil {
		t.Fatal(err)
	}
	root := surface.Node{"type": "stack", "children": []interface{}{
		map[string]interface{}{"type": "action", "action_id": "lamp", "label": "Lamp",
			"mqtt": map[string]interface{}{"topic": lampTopic, "payload": `{"state":"TOGGLE"}`}},
		map[string]interface{}{"type": "action", "action_id": "lamp_on", "label": "Lamp on",
			"mqtt": map[string]interface{}{"topic": lampTopic, "payload": `{"state":"ON"}`}},
		map[string]interface{}{"type": "action", "action_id": "desk", "label": "Desk",
			"mqtt": map[string]interface{}{"topic": deskTopic, "payload": "ON"}},
		map[string]interface{}{"type": "action", "action_id": "fan", "label": "Fan",
			"mqtt": map[string]interface{}{"topic": fanTopic, "payload": "ON"}},
		map[string]interface{}{"type": "action", "action_id": "ask", "label": "Ask"},
	}}
	if _, err := hub.Apply(sess.Key, &surface.Op{Op: surface.OpCanvasSet, Canvas: &surface.Canvas{Root: root}}); err != nil {
		t.Fatal(err)
	}
	fake := &fakeMQTT{st: types.MQTTServiceStatus{
		Connected: true, PublishAllowed: true, QoS: 1,
		ApprovalExemptTopics: []string{lampTopic, deskTopic},
	}}
	gw.actionMQTT.svc = fake
	rec := &memPolicyRecorder{}
	gw.actionMQTT.audit = policy.New(config.ToolPolicyConfig{}.Resolve(nil), rec) // the default table: allow
	return &tapHarness{gw: gw, store: store, key: sess.Key, mqtt: fake, audit: rec}
}

func (h *tapHarness) owner() *Client {
	c := newTestWSClient("owner")
	c.setSurfaceCapable(true)
	return c
}

func tapMessage(key, action string) *protocol.SurfaceEvent {
	return &protocol.SurfaceEvent{
		BaseMessage: protocol.BaseMessage{Type: protocol.TypeSurfaceEvent, ID: "ev_" + action},
		SessionKey:  key, RequestID: "req_" + action, ActionID: action,
	}
}

func (h *tapHarness) tap(c *Client, action string) {
	h.gw.handleSurfaceEvent(context.Background(), c, tapMessage(h.key, action))
}

// turns is the number of taps that became turns (see newTapHarness).
func (h *tapHarness) turns(t *testing.T) int {
	t.Helper()
	var n int
	if err := h.store.DB().QueryRow(`SELECT COUNT(*) FROM ingest_dlq WHERE text LIKE '[surface action]%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (h *tapHarness) storedMessages(t *testing.T) int {
	t.Helper()
	msgs, err := h.store.GetMessages(h.key, 100)
	if err != nil {
		t.Fatal(err)
	}
	return len(msgs)
}

// waitFrame waits for the next frame to c (direct publishes answer from
// another goroutine).
func waitFrame(t *testing.T, c *Client) map[string]interface{} {
	t.Helper()
	select {
	case data := <-c.Send:
		var out map[string]interface{}
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return out
	case <-time.After(3 * time.Second):
		t.Fatal("no frame was sent")
		return nil
	}
}

func noFrame(t *testing.T, c *Client) {
	t.Helper()
	select {
	case data := <-c.Send:
		t.Fatalf("unexpected frame: %s", data)
	case <-time.After(50 * time.Millisecond):
	}
}

func wantError(t *testing.T, c *Client, code string) {
	t.Helper()
	msg := waitFrame(t, c)
	if msg["type"] != "error_response" || msg["code"] != code {
		t.Fatalf("got %v, want error_response %s", msg, code)
	}
}

// setPolicy replaces the policy engine with one whose table gives
// home.mqtt decision d.
func (h *tapHarness) setPolicy(d policy.Decision) {
	h.gw.actionMQTT.audit = policy.New(policy.Config{
		Mode: policy.ModeShadow, Default: policy.Allow,
		Classes: map[string]policy.Decision{"home.mqtt": d},
	}, h.audit)
}

// putHome adds a home tile with one action.
func (h *tapHarness) putHome(t *testing.T, w *surface.Widget) {
	t.Helper()
	if _, err := h.gw.surface.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: w}); err != nil {
		t.Fatal(err)
	}
}

func homeAction(id, topic, payload string) surface.Node {
	return surface.Node{"type": "action", "action_id": id, "label": id,
		"mqtt": map[string]interface{}{"topic": topic, "payload": payload}}
}

// frozenLimits installs rate limiters on a clock that does not move.
func (h *tapHarness) frozenLimits() {
	frozen := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return frozen }
	per := ratelimit.NewTokenBuckets(directPerTopicBurst, directPerTopicRate, directMaxTopicKeys)
	per.SetClock(clock)
	global := ratelimit.NewTokenBuckets(directGlobalBurst, directGlobalRate, 1)
	global.SetClock(clock)
	h.gw.actionMQTT.perTopic, h.gw.actionMQTT.global = per, global
}

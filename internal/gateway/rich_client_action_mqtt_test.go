package gateway

import (
	"context"
	"encoding/json"
	"errors"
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

// fakeMQTT stands in for the MQTT service the tool and the direct path
// share.
type fakeMQTT struct {
	mu   sync.Mutex
	st   types.MQTTServiceStatus
	err  error
	pubs []fakePublish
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
)

type tapHarness struct {
	gw    *Gateway
	store *sessions.Store
	key   string
	mqtt  *fakeMQTT
	audit *memPolicyRecorder
}

// newTapHarness builds a gateway with a session whose canvas has three
// buttons: "lamp" (a direct publish to an exempt topic), "fan" (a publish
// to a topic that needs approval) and "ask" (no MQTT). The turn path is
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
		map[string]interface{}{"type": "action", "action_id": "fan", "label": "Fan",
			"mqtt": map[string]interface{}{"topic": fanTopic, "payload": "ON"}},
		map[string]interface{}{"type": "action", "action_id": "ask", "label": "Ask"},
	}}
	if _, err := hub.Apply(sess.Key, &surface.Op{Op: surface.OpCanvasSet, Canvas: &surface.Canvas{Root: root}}); err != nil {
		t.Fatal(err)
	}
	fake := &fakeMQTT{st: types.MQTTServiceStatus{
		Connected: true, PublishAllowed: true, QoS: 1,
		ApprovalExemptTopics: []string{lampTopic},
	}}
	gw.actionMQTT.svc = fake
	rec := &memPolicyRecorder{}
	gw.actionMQTT.audit = policy.New(config.ToolPolicyConfig{}.Resolve(nil), rec)
	return &tapHarness{gw: gw, store: store, key: sess.Key, mqtt: fake, audit: rec}
}

func (h *tapHarness) owner() *Client {
	c := newTestWSClient("owner")
	c.setSurfaceCapable(true)
	return c
}

func (h *tapHarness) tap(c *Client, action string) {
	h.gw.handleSurfaceEvent(context.Background(), c, &protocol.SurfaceEvent{
		BaseMessage: protocol.BaseMessage{Type: protocol.TypeSurfaceEvent, ID: "ev_" + action},
		SessionKey:  h.key, RequestID: "req_" + action, ActionID: action,
	})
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

func TestTapOnExemptTopicPublishesWithoutATurn(t *testing.T) {
	h := newTapHarness(t)
	c := h.owner()
	h.tap(c, "lamp")
	ack := waitFrame(t, c)
	if ack["type"] != "surface_ack" || ack["action_id"] != "lamp" || ack["ok"] != true || ack["request_id"] != "req_lamp" {
		t.Fatalf("ack = %v", ack)
	}
	pubs := h.mqtt.published()
	if len(pubs) != 1 {
		t.Fatalf("published %d times, want once: %+v", len(pubs), pubs)
	}
	if p := pubs[0]; p.topic != lampTopic || p.payload != `{"state":"TOGGLE"}` || p.qos != 1 || p.retained {
		t.Fatalf("publish = %+v, want the bound topic and payload, QoS from config, not retained", p)
	}
	if n := h.turns(t); n != 0 {
		t.Fatalf("%d turns, want none", n)
	}
	if n := h.storedMessages(t); n != 0 {
		t.Fatalf("%d messages stored, want none", n)
	}
	recs := h.audit.records()
	if len(recs) != 1 {
		t.Fatalf("audit records = %+v", recs)
	}
	if r := recs[0]; r.Class != "home.mqtt.publish" || r.Origin != "tap" || r.Target != lampTopic ||
		!strings.Contains(r.Purpose, "published") || strings.Contains(r.Purpose, "TOGGLE") {
		t.Fatalf("audit record = %+v", r)
	}
}

func TestTapOnHomeTilePublishesWithoutATurn(t *testing.T) {
	h := newTapHarness(t)
	if _, err := h.gw.surface.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{
		ID: "lights", Title: "Lights", Root: surface.Node{"type": "action", "action_id": "desk", "label": "Desk",
			"mqtt": map[string]interface{}{"topic": lampTopic, "payload": "ON"}},
	}}); err != nil {
		t.Fatal(err)
	}
	c := h.owner()
	c.setHomeCapable(true)
	h.tap(c, "desk")
	if ack := waitFrame(t, c); ack["type"] != "surface_ack" {
		t.Fatalf("got %v, want surface_ack", ack)
	}
	if pubs := h.mqtt.published(); len(pubs) != 1 || pubs[0].payload != "ON" || pubs[0].retained {
		t.Fatalf("published %+v", pubs)
	}
	if h.turns(t) != 0 || h.storedMessages(t) != 0 {
		t.Fatal("a home tap made a turn")
	}
}

func TestTapsThatStayTurns(t *testing.T) {
	cases := []struct {
		name   string
		action string
		setup  func(h *tapHarness, c *Client)
	}{
		{"action without mqtt", "ask", nil},
		{"topic needs approval", "fan", nil},
		{"publish not allowed", "lamp", func(h *tapHarness, _ *Client) {
			h.mqtt.set(func(st *types.MQTTServiceStatus) { st.PublishAllowed = false })
		}},
		{"approval required, no exemptions", "lamp", func(h *tapHarness, _ *Client) {
			h.mqtt.set(func(st *types.MQTTServiceStatus) { st.ApprovalExemptTopics = nil })
		}},
		{"non-owner connection", "lamp", func(_ *tapHarness, c *Client) {
			c.Owner = false
			c.UserID = "user1"
		}},
		{"same id with another binding elsewhere", "lamp", func(h *tapHarness, _ *Client) {
			if _, err := h.gw.surface.Apply(h.key, &surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{
				ID: "dup", Root: surface.Node{"type": "action", "action_id": "lamp", "label": "Lamp",
					"mqtt": map[string]interface{}{"topic": lampTopic, "payload": "OFF"}},
			}}); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTapHarness(t)
			c := h.owner()
			if tc.setup != nil {
				tc.setup(h, c)
			}
			h.tap(c, tc.action)
			if n := h.turns(t); n != 1 {
				t.Fatalf("%d turns, want 1", n)
			}
			if pubs := h.mqtt.published(); len(pubs) != 0 {
				t.Fatalf("published %+v, want nothing", pubs)
			}
			if recs := h.audit.records(); len(recs) != 0 {
				t.Fatalf("audit records for a turn: %+v", recs)
			}
			noFrame(t, c)
		})
	}

	// With approval turned off every topic is exempt.
	h := newTapHarness(t)
	h.mqtt.set(func(st *types.MQTTServiceStatus) { st.ApprovalDisabled = true; st.ApprovalExemptTopics = nil })
	c := h.owner()
	h.tap(c, "fan")
	if ack := waitFrame(t, c); ack["type"] != "surface_ack" || h.turns(t) != 0 {
		t.Fatalf("approval off: got %v and %d turns", ack, h.turns(t))
	}
}

func TestTapsRefusedWithoutATurn(t *testing.T) {
	cases := []struct {
		name  string
		code  string
		setup func(h *tapHarness)
	}{
		{"broker down", "mqtt_unavailable", func(h *tapHarness) {
			h.mqtt.set(func(st *types.MQTTServiceStatus) { st.Connected = false })
		}},
		{"publish fails", "mqtt_failed", func(h *tapHarness) {
			h.mqtt.mu.Lock()
			h.mqtt.err = errors.New("no PUBACK")
			h.mqtt.mu.Unlock()
		}},
		{"guard refuses", "mqtt_refused", func(h *tapHarness) {
			h.gw.actionMQTT.guard = func(topic string) error {
				if topic == lampTopic {
					return errors.New("entity is tier locked")
				}
				return nil
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTapHarness(t)
			tc.setup(h)
			c := h.owner()
			h.tap(c, "lamp")
			wantError(t, c, tc.code)
			if pubs := h.mqtt.published(); len(pubs) != 0 {
				t.Fatalf("published %+v", pubs)
			}
			if h.turns(t) != 0 || h.storedMessages(t) != 0 {
				t.Fatal("a refused tap made a turn")
			}
			recs := h.audit.records()
			if len(recs) != 1 || !strings.Contains(recs[0].Purpose, tc.code) {
				t.Fatalf("audit = %+v, want one record naming %s", recs, tc.code)
			}
		})
	}

	// No MQTT service at all (MQTT not configured).
	h := newTapHarness(t)
	h.gw.actionMQTT.svc = nil
	c := h.owner()
	h.tap(c, "lamp")
	wantError(t, c, "mqtt_unavailable")
	if h.turns(t) != 0 {
		t.Fatal("a tap without an MQTT service made a turn")
	}
}

func TestTapIsRateLimited(t *testing.T) {
	h := newTapHarness(t)
	frozen := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return frozen }
	per := ratelimit.NewTokenBuckets(directPerActionBurst, directPerActionRate, directMaxActionKeys)
	per.SetClock(clock)
	global := ratelimit.NewTokenBuckets(directGlobalBurst, directGlobalRate, 1)
	global.SetClock(clock)
	h.gw.actionMQTT.perAction, h.gw.actionMQTT.global = per, global

	c := h.owner()
	for i := 0; i < directPerActionBurst; i++ {
		h.tap(c, "lamp")
		if msg := waitFrame(t, c); msg["type"] != "surface_ack" {
			t.Fatalf("tap %d: got %v", i, msg)
		}
	}
	h.tap(c, "lamp")
	wantError(t, c, "rate_limited")
	if pubs := h.mqtt.published(); len(pubs) != directPerActionBurst {
		t.Fatalf("published %d, want %d", len(pubs), directPerActionBurst)
	}
	if h.turns(t) != 0 {
		t.Fatal("a limited tap made a turn")
	}
	recs := h.audit.records()
	if last := recs[len(recs)-1]; !strings.Contains(last.Purpose, "rate_limited") {
		t.Fatalf("last audit record = %+v", last)
	}
}

func TestTapWhileDrainingIsDeclined(t *testing.T) {
	h := newTapHarness(t)
	h.gw.shutdownMgr = NewShutdownManager(h.gw.logger, h.gw)
	h.gw.shutdownMgr.state.Store(int32(StateDraining))
	c := h.owner()
	for _, action := range []string{"lamp", "ask"} {
		h.tap(c, action)
		if msg := waitFrame(t, c); msg["type"] != "system" || !strings.Contains(msg["content"].(string), "restarting") {
			t.Fatalf("%s: got %v, want the restarting notice", action, msg)
		}
	}
	if pubs := h.mqtt.published(); len(pubs) != 0 {
		t.Fatalf("published while draining: %+v", pubs)
	}
	if h.turns(t) != 0 {
		t.Fatal("a turn was made while draining")
	}
	if recs := h.audit.records(); len(recs) != 1 || !strings.Contains(recs[0].Purpose, "draining") {
		t.Fatalf("audit = %+v, want one draining record for the bound action", recs)
	}
}

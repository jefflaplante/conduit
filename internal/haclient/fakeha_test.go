package haclient

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"conduit/internal/entities/ha"

	"github.com/gorilla/websocket"
)

const testToken = "tok-SYNTHETIC-abcdef0123456789"

// fakeHA is a Home Assistant stand-in: the WebSocket API (auth, sync
// commands, subscriptions, call_service) and the REST endpoints used.
type fakeHA struct {
	t   *testing.T
	srv *httptest.Server

	mu         sync.Mutex
	token      string
	states     []map[string]any
	wsDown     bool       // answer /api/websocket with 503
	oversize   bool       // answer get_states with a message over the limit
	received   [][]string // message types per connection
	conn       *fakeConn
	conns      int
	onCall     func(domain, service string, data map[string]any) (bool, map[string]any)
	restCalls  []restCall
	restStatus func(path string) (int, string)
	statesGets int
}

type restCall struct {
	Path, Auth string
	Body       map[string]any
}

type fakeConn struct {
	c  *websocket.Conn
	mu sync.Mutex
}

func (fc *fakeConn) send(v any) error {
	b, _ := json.Marshal(v)
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return fc.c.WriteMessage(websocket.TextMessage, b)
}

func newFakeHA(t *testing.T) *fakeHA {
	f := &fakeHA{t: t, token: testToken, states: []map[string]any{
		{"entity_id": "light.kitchen_ceiling", "state": "on", "attributes": map[string]any{"brightness": 128, "supported_color_modes": []any{"brightness"}}},
		{"entity_id": "switch.desk_lamp", "state": "off", "attributes": map[string]any{}},
	}}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/websocket", f.serveWS)
	mux.HandleFunc("/api/states", f.serveStates)
	mux.HandleFunc("/api/services/", f.serveService)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeHA) cfg() ha.Config {
	return ha.Config{Enabled: true, URL: f.srv.URL, Token: testToken}
}

func (f *fakeHA) serveWS(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	down := f.wsDown
	f.mu.Unlock()
	if down {
		http.Error(w, "starting", http.StatusServiceUnavailable)
		return
	}
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	c, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer c.Close()
	fc := &fakeConn{c: c}
	_ = fc.send(map[string]any{"type": "auth_required", "ha_version": "2026.1.0"})
	var auth struct {
		Type        string `json:"type"`
		AccessToken string `json:"access_token"`
	}
	if err := c.ReadJSON(&auth); err != nil {
		return
	}
	f.mu.Lock()
	ok := auth.Type == "auth" && auth.AccessToken == f.token
	f.mu.Unlock()
	if !ok {
		_ = fc.send(map[string]any{"type": "auth_invalid", "message": "Invalid access token or password"})
		return
	}
	_ = fc.send(map[string]any{"type": "auth_ok"})
	f.mu.Lock()
	f.conn = fc
	f.conns++
	idx := len(f.received)
	f.received = append(f.received, nil)
	f.mu.Unlock()
	for {
		var m map[string]any
		if err := c.ReadJSON(&m); err != nil {
			return
		}
		typ, _ := m["type"].(string)
		id := m["id"]
		f.mu.Lock()
		f.received[idx] = append(f.received[idx], typ)
		f.mu.Unlock()
		result := func(v any) { _ = fc.send(map[string]any{"id": id, "type": "result", "success": true, "result": v}) }
		switch typ {
		case "get_config":
			result(map[string]any{"unit_system": map[string]any{"temperature": "°F"}, "location_name": "x"})
		case "subscribe_events":
			result(nil)
		case "config/area_registry/list":
			result([]any{map[string]any{"area_id": "kitchen", "name": "Kitchen"}, "garbage"})
		case "config/device_registry/list":
			result([]any{map[string]any{"id": "d1", "name": "Bulb", "name_by_user": "Ceiling bulb", "area_id": "kitchen",
				"identifiers": []any{[]any{"hue", "x"}, []any{1, 2}, []any{"mqtt", "zigbee2mqtt_0x00158d0001aaaaaa"}}}})
		case "config/entity_registry/list":
			result([]any{map[string]any{"entity_id": "light.kitchen_ceiling", "unique_id": "u-light", "device_id": nil,
				"area_id": "kitchen", "name": nil, "original_name": "Ceiling", "disabled_by": nil, "platform": "hue"},
				map[string]any{"entity_id": 7}})
		case "get_states":
			f.mu.Lock()
			f.statesGets++
			states := f.states
			big := f.oversize
			f.mu.Unlock()
			if big {
				result([]any{map[string]any{"entity_id": "sensor.big", "state": strings.Repeat("x", 64<<10)}})
				continue
			}
			result(states)
		case "call_service":
			f.mu.Lock()
			on := f.onCall
			f.mu.Unlock()
			data, _ := m["service_data"].(map[string]any)
			okCall, errObj := true, map[string]any(nil)
			if on != nil {
				okCall, errObj = on(m["domain"].(string), m["service"].(string), data)
			}
			_ = fc.send(map[string]any{"id": id, "type": "result", "success": okCall, "result": nil, "error": errObj})
		default:
			_ = fc.send(map[string]any{"id": id, "type": "result", "success": false, "error": map[string]any{"code": "unknown_command"}})
		}
	}
}

func (f *fakeHA) serveStates(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		http.Error(w, "401: Unauthorized", http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	f.statesGets++
	states := f.states
	f.mu.Unlock()
	_ = json.NewEncoder(w).Encode(states)
}

func (f *fakeHA) serveService(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	b, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(b, &body)
	f.mu.Lock()
	f.restCalls = append(f.restCalls, restCall{Path: r.URL.Path, Auth: r.Header.Get("Authorization"), Body: body})
	status := f.restStatus
	f.mu.Unlock()
	if status != nil {
		code, text := status(r.URL.Path)
		if code == http.StatusFound {
			http.Redirect(w, r, "http://elsewhere.example.com/", code)
			return
		}
		if code == -1 { // slow
			time.Sleep(300 * time.Millisecond)
			code = 200
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(text))
		return
	}
	_, _ = w.Write([]byte("[]"))
}

// push sends an event on the current connection.
func (f *fakeHA) push(event map[string]any) {
	f.mu.Lock()
	fc := f.conn
	f.mu.Unlock()
	if fc == nil {
		f.t.Fatal("no connection to push to")
	}
	if err := fc.send(map[string]any{"id": 2, "type": "event", "event": event}); err != nil {
		f.t.Fatalf("push: %v", err)
	}
}

// drop closes the current connection from the server side.
func (f *fakeHA) drop() {
	f.mu.Lock()
	fc := f.conn
	f.conn = nil
	f.mu.Unlock()
	if fc != nil {
		_ = fc.c.Close()
	}
}

func (f *fakeHA) messages(conn int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if conn >= len(f.received) {
		return nil
	}
	return append([]string(nil), f.received[conn]...)
}

func (f *fakeHA) connCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.conns
}

// recSink records what the client delivers.
type recSink struct {
	mu        sync.Mutex
	log       []string
	dumps     [][]ha.StateEvent
	events    []ha.StateEvent
	entries   []ha.RegistryEntry
	devices   []ha.Device
	areas     []ha.Area
	regs      int
	unit      string
	connected bool
}

func (s *recSink) note(x string) { s.log = append(s.log, x) }

func (s *recSink) SetRegistries(e []ha.RegistryEntry, d []ha.Device, a []ha.Area) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.note("registries")
	s.entries, s.devices, s.areas = e, d, a
	s.regs++
	return nil
}

func (s *recSink) SetStates(all []ha.StateEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.note("states")
	s.dumps = append(s.dumps, all)
	return nil
}

func (s *recSink) HandleState(ev ha.StateEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.note("event")
	s.events = append(s.events, ev)
	return nil
}

func (s *recSink) SetConnected(up bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if up {
		s.note("connected")
	} else {
		s.note("disconnected")
	}
	s.connected = up
	return nil
}

func (s *recSink) SetUnitSystem(u string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.note("unit")
	s.unit = u
	return nil
}

func (s *recSink) snapshot() recSink {
	s.mu.Lock()
	defer s.mu.Unlock()
	return recSink{log: append([]string(nil), s.log...), dumps: append([][]ha.StateEvent(nil), s.dumps...),
		events: append([]ha.StateEvent(nil), s.events...), entries: s.entries, devices: s.devices, areas: s.areas,
		regs: s.regs, unit: s.unit, connected: s.connected}
}

var testTiming = timing{
	callTimeout:      200 * time.Millisecond,
	requestTimeout:   2 * time.Second,
	handshakeTimeout: 2 * time.Second,
	pingInterval:     50 * time.Millisecond,
	readTimeout:      2 * time.Second,
	backoffMin:       20 * time.Millisecond,
	backoffMax:       100 * time.Millisecond,
	stableAfter:      time.Minute,
	pollInterval:     40 * time.Millisecond,
	registryMinGap:   200 * time.Millisecond,
	registryDebounce: 50 * time.Millisecond,
	maxMessage:       32 << 10,
	maxQueued:        100,
}

// newTestClient returns a client for f whose log lines go to logs.
func newTestClient(t *testing.T, f *fakeHA, logs *syncBuffer) *Client {
	t.Helper()
	c, err := newClient(Options{Config: f.cfg(), Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}, testTiming)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

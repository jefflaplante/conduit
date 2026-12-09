package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"log/slog"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/entities"
	"conduit/internal/mqtt"
	"conduit/internal/mqttevents"
	"conduit/internal/policy"
	"conduit/internal/surface"
	"conduit/internal/tools/debuglog"
)

// drainResults reads every entity_result queued for c (commands answered
// on the read loop are queued synchronously).
func drainResults(c *Client) (codes map[string]int) {
	codes = map[string]int{}
	for {
		select {
		case data := <-c.Send:
			var m map[string]interface{}
			_ = json.Unmarshal(data, &m)
			if m["type"] == "entity_result" {
				code, _ := m["code"].(string)
				codes[code]++
			}
		default:
			return codes
		}
	}
}

// frozenCmdLimit puts the per-connection command buckets made from now on
// on a clock that moves only when the test says so.
func (eh *entityHarness) frozenCmdLimit() *time.Time {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	eh.h.cmdClock = func() time.Time { return now }
	return &now
}

// A non-owner sending entity_command at line rate leaves no policy
// record and a bounded number of log lines; the owner is unaffected.
func TestEntityCommandFloodFromNonOwner(t *testing.T) {
	eh := newEntityHarness(t, true)
	eh.frozenCmdLimit()
	guest := newTestWSClient("guest")
	guest.Owner = false
	guest.Send = make(chan []byte, 20000)
	before := strings.Count(eh.logs.String(), "\n")
	for i := 0; i < 10000; i++ {
		eh.gw.handleEntityCommand(guest, entityCmd("ec_1", "lock.front_door", "unlock", "", "", ""))
	}
	codes := drainResults(guest)
	if codes["denied"] != entityCmdBurst || codes["rate_limited"] != 10000-entityCmdBurst {
		t.Fatalf("answers %v", codes)
	}
	if recs := eh.audit.records(); len(recs) != 0 {
		t.Fatalf("%d policy records from a non-owner", len(recs))
	}
	if n := strings.Count(eh.logs.String(), "\n") - before; n > homeDropLogBurst {
		t.Fatalf("%d log lines for the flood", n)
	}
	owner := eh.client(t, "owner", eh.key)
	r := eh.command(t, owner, entityCmd("ec_2", "light.kitchen_ceiling", "turn_on", "", "", ""))
	wantEntityResult(t, r, "ec_2", "light.kitchen_ceiling", "ok")
}

// Invalid frames from a capable owner are audited at most at the limiter's
// rate; once it refills, the same connection works again.
func TestEntityCommandInvalidFloodFromOwner(t *testing.T) {
	eh := newEntityHarness(t, true)
	now := eh.frozenCmdLimit()
	c := eh.client(t, "owner", eh.key)
	c.Send = make(chan []byte, 20000)
	for i := 0; i < 10000; i++ {
		eh.gw.handleEntityCommand(c, entityCmd("ec_1", "light.kitchen_ceiling", "explode", "", "", ""))
	}
	codes := drainResults(c)
	if codes["invalid"] != entityCmdBurst || codes["rate_limited"] != 10000-entityCmdBurst {
		t.Fatalf("answers %v", codes)
	}
	if recs := eh.audit.records(); len(recs) != entityCmdBurst {
		t.Fatalf("%d policy records, want %d", len(recs), entityCmdBurst)
	}
	// Another owner connection is not limited by this one.
	other := eh.client(t, "owner2", eh.key)
	wantEntityResult(t, eh.command(t, other, entityCmd("ec_2", "switch.desk_lamp", "turn_on", "", "", "")), "ec_2", "switch.desk_lamp", "ok")
	// And this one works again once its bucket refills.
	*now = now.Add(time.Second)
	wantEntityResult(t, eh.command(t, c, entityCmd("ec_3", "light.kitchen_ceiling", "turn_on", "", "", "")), "ec_3", "light.kitchen_ceiling", "ok")
}

// What a client may command is what it is shown: never an entity that is
// only on a hidden or dismissed home tile, or only in a session it watches
// without having it open.
func TestEntityCommandNotShownCases(t *testing.T) {
	eh := newEntityHarness(t, true)
	eh.gw.surface.SetRefreshScheduler(nopRefresher{})
	put := func(w *surface.Widget) {
		t.Helper()
		if _, err := eh.gw.surface.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: w}); err != nil {
			t.Fatal(err)
		}
	}
	put(&surface.Widget{ID: "lamp", Hidden: true, Root: entityRoot("switch.desk_lamp")})
	put(&surface.Widget{ID: "garage", Refresh: &surface.Refresh{Every: "1h", Instructions: "x"}, Root: entityRoot("cover.garage_door")})
	if _, _, err := eh.gw.surface.DismissHome("garage"); err != nil {
		t.Fatal(err)
	}
	eh.setCanvas(t, eh.other, "light.kitchen_ceiling")
	eh.setCanvas(t, eh.key)
	c := eh.client(t, "owner", eh.key)
	c.Watch(eh.other)
	for i, tc := range []struct{ entity, action string }{
		{"switch.desk_lamp", "turn_on"},      // hidden home tile
		{"cover.garage_door", "open"},        // dismissed home tile
		{"light.kitchen_ceiling", "turn_on"}, // watched, not active
	} {
		id := "ec_" + letters(i)
		wantEntityResult(t, eh.command(t, c, entityCmd(id, tc.entity, tc.action, "", "", "")), id, tc.entity, "not_shown")
	}
	if pubs := eh.mqtt.published(); len(pubs) != 0 {
		t.Fatalf("published %+v", pubs)
	}
	// Making the watched session active makes its entity commandable.
	c.SetSessionKey(eh.other)
	wantEntityResult(t, eh.command(t, c, entityCmd("ec_x", "light.kitchen_ceiling", "turn_on", "", "", "")), "ec_x", "light.kitchen_ceiling", "ok")
	c.SetSessionKey(eh.key)
	wantEntityResult(t, eh.command(t, c, entityCmd("ec_y", "light.kitchen_ceiling", "turn_off", "", "", "")), "ec_y", "light.kitchen_ceiling", "not_shown")
}

// A command whose connection closed while Do ran sends nothing and leaves
// no confirmation token behind.
func TestEntityCommandAfterCloseForgetsItsToken(t *testing.T) {
	eh := newEntityHarness(t, true)
	c := eh.client(t, "owner", eh.key)
	c.markDone() // closed while the command is in flight
	tap := entityTap{client: c, requestID: "ec_1", entity: "cover.garage_door", action: "open"}
	req := entities.Request{Origin: entities.OriginTap, Conn: c.ID,
		Command: entities.Command{Entity: "cover.garage_door", Action: "open"}}
	eh.gw.runEntityCommand(eh.h, tap, req)
	if n := eh.h.cmd.Confirmations(c.ID); n != 0 {
		t.Fatalf("%d tokens left for a closed connection", n)
	}
	for len(c.Send) > 0 {
		var m map[string]interface{}
		_ = json.Unmarshal(<-c.Send, &m)
		if m["type"] == "entity_result" {
			t.Fatalf("result sent to a closed connection: %v", m)
		}
	}
}

// A client whose buffer is more than half full gets no entity frame, and
// is owed a snapshot once it has room.
func TestEntityPushLeavesHeadroom(t *testing.T) {
	eh := newEntityHarness(t, true)
	c := eh.client(t, "owner", eh.key)
	eh.entityFrame(t, c)
	for len(c.Send)*2 <= cap(c.Send) {
		c.Send <- []byte(`{"type":"filler"}`)
	}
	filled := len(c.Send)
	eh.h.handleMessage("zigbee2mqtt/Kitchen ceiling", []byte(`{"state":"ON"}`), false)
	eh.waitPending(t, "light.kitchen_ceiling", "on")
	eh.h.push.tick()
	if len(c.Send) != filled {
		t.Fatalf("a frame was queued into a buffer over half full (%d -> %d)", filled, len(c.Send))
	}
	for len(c.Send) > 0 {
		<-c.Send
	}
	m := eh.entityFrame(t, c)
	if m["snapshot"] != true || frameEntities(m)["light.kitchen_ceiling"]["state"] != "on" {
		t.Fatalf("after room: %v", m)
	}
}

// Catch-up snapshots for one client come at most once a second.
func TestEntityStaleSnapshotsBackOff(t *testing.T) {
	eh := newEntityHarness(t, true)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	eh.h.push.now = func() time.Time { return now }
	c := eh.client(t, "owner", eh.key)
	eh.entityFrame(t, c)
	eh.h.push.mu.Lock()
	ec := eh.h.push.clients[c.ID]
	eh.h.push.mu.Unlock()
	snapshots := func() int {
		n := 0
		for len(c.Send) > 0 {
			var m map[string]interface{}
			_ = json.Unmarshal(<-c.Send, &m)
			if m["snapshot"] == true {
				n++
			}
		}
		return n
	}
	ec.stale = true
	eh.h.push.tick()
	if n := snapshots(); n != 1 {
		t.Fatalf("first catch-up: %d snapshots", n)
	}
	ec.stale = true // lost again right away
	for i := 0; i < 3; i++ {
		now = now.Add(200 * time.Millisecond)
		eh.h.push.tick()
	}
	if n := snapshots(); n != 0 {
		t.Fatalf("%d catch-up snapshots within a second", n)
	}
	now = now.Add(time.Second)
	eh.h.push.tick()
	if n := snapshots(); n != 1 {
		t.Fatalf("after a second: %d snapshots", n)
	}
}

// A snapshot over the frame cap is sent in parts: a snapshot with the home
// tile entities first, then deltas with the rest, until the client has
// every entity. One warning per client.
func TestEntityOversizedSnapshotArrivesComplete(t *testing.T) {
	eh := newEntityHarness(t, true)
	c := eh.client(t, "owner", eh.key)
	eh.entityFrame(t, c)
	all := len(eh.h.reg.Snapshot(canvasAndHome))
	b, _ := json.Marshal(eh.h.reg.Snapshot(canvasAndHome))
	eh.h.push.maxBytes = len(b)/3 + frameOverhead // the shown set is about 3x a frame

	eh.gw.helloEntities(c, true)
	first := eh.entityFrame(t, c)
	if first["snapshot"] != true {
		t.Fatalf("first frame: %v", first)
	}
	got := frameEntities(first)
	if got["switch.desk_lamp"] == nil {
		t.Fatalf("home entity not in the first frame: %v", frameIDs(first))
	}
	if len(got) >= all {
		t.Fatalf("fixture: the snapshot fit in one frame (%d)", len(got))
	}
	for i := 0; i < 10 && len(got) < all; i++ {
		m := eh.entityFrame(t, c)
		if m["snapshot"] == true {
			t.Fatalf("unexpected snapshot mid-sequence")
		}
		for id, e := range frameEntities(m) {
			got[id] = e
		}
	}
	if len(got) != all {
		t.Fatalf("client has %d of %d entities", len(got), all)
	}
	if n := strings.Count(eh.logs.String(), "entity snapshot over the frame cap"); n != 1 {
		t.Fatalf("%d warnings", n)
	}

	// A change of the shown set mid-sequence restarts it with a fresh
	// snapshot, which again ends complete.
	eh.gw.helloEntities(c, true)
	eh.entityFrame(t, c) // first part
	eh.setCanvas(t, eh.key, "light.kitchen_ceiling", "cover.garage_door", "sensor.water_flow")
	m := eh.entityFrame(t, c)
	if m["snapshot"] != true {
		t.Fatalf("restart: %v", m)
	}
	want := []string{"cover.garage_door", "light.kitchen_ceiling", "sensor.water_flow", "switch.desk_lamp"}
	got = frameEntities(m)
	for i := 0; i < 10 && len(got) < len(want); i++ {
		for id, e := range frameEntities(eh.entityFrame(t, c)) {
			got[id] = e
		}
	}
	var ids []string
	for id := range got {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("after restart the client has %v", ids)
	}
	eh.noEntityFrame(t, c)
}

// The command limit lives on the connection: thousands of short-lived
// connections cannot use up a new owner's allowance.
func TestEntityCommandLimitIsPerConnection(t *testing.T) {
	eh := newEntityHarness(t, true)
	for i := 0; i < 5000; i++ {
		guest := newTestWSClient("guest_" + letters(i))
		guest.Owner = false
		guest.Send = make(chan []byte, 64)
		for j := 0; j < 3; j++ {
			eh.gw.handleEntityCommand(guest, entityCmd("ec_1", "lock.front_door", "unlock", "", "", ""))
		}
		eh.gw.forgetEntityClient(guest)
	}
	owner := eh.client(t, "owner", eh.key)
	wantEntityResult(t, eh.command(t, owner, entityCmd("ec_2", "light.kitchen_ceiling", "turn_on", "", "", "")), "ec_2", "light.kitchen_ceiling", "ok")
}

// With home devices on, an event rule on "#" sees only owner traffic: a
// feed-only message does not fire it, an owner-topic message does, and the
// entity sources get both. A message both filters match reaches each kind
// of observer once.
func TestEventRulesDoNotSeeFeedOnlyTraffic(t *testing.T) {
	cfg := homeTestConfig(config.HomeConfig{Enabled: true, Zigbee2MQTT: &entities.Z2MConfig{}})
	cfg.MQTT.Topics = []string{"acme/#", "zigbee2mqtt/+/availability"}
	cfg.MQTT.Events = &config.MQTTEventsConfig{Enabled: true, Rules: []config.MQTTEventRule{{
		ID: "everything", Topic: "#",
		Condition: config.MQTTEventCondition{Type: "threshold", Op: "gte", Value: 0},
		Action:    config.MQTTEventAction{Type: "queue", PromptTemplate: "A reading arrived on a watched topic; check whether the value matters and note it."},
	}}}
	gw, _, _ := newTestGatewayWithRouter(t)
	gw.mqttService = mqtt.NewService(cfg.MQTT)
	q := &recordingQueuer{}
	eng, err := newMQTTEventsEngine(cfg.MQTT, nil, q, gw.mqttService, nil)
	if err != nil || eng == nil {
		t.Fatalf("engine: %v", err)
	}
	eng.Start(context.Background())
	t.Cleanup(eng.Stop)
	gw.mqttService.OnEvent(eng.HandleEvent) // as initMQTTEvents does
	gw.initHomeEntities(cfg)
	t.Cleanup(gw.stopHomeEntities)

	inject := func(topic, payload string) {
		gw.mqttService.InjectForTest(mqtt.Event{Topic: topic, Payload: []byte(payload), Timestamp: time.Now()})
	}
	inject("zigbee2mqtt/bridge/devices", entityDevicesJSON)
	inject("zigbee2mqtt/Desk lamp", `{"state":"ON","linkquality":7}`)
	inject("zigbee2mqtt/Desk lamp/set", `5`) // a numeric feed-only payload the rule would match
	time.Sleep(100 * time.Millisecond)
	if n := q.count(); n != 0 {
		t.Fatalf("the rule fired %d times on feed-only traffic", n)
	}
	if e, ok := gw.homeEntities.reg.Get("switch.desk_lamp"); !ok || e.State != "on" {
		t.Fatalf("the entity source missed feed-only traffic: %+v", e)
	}
	inject("acme/water/state", `5`)
	waitFor(t, 3*time.Second, "the rule on an owner topic", func() bool { return q.count() == 1 })
	inject("zigbee2mqtt/Desk lamp/availability", `5`) // both filters
	waitFor(t, 3*time.Second, "the rule on a topic both filters match", func() bool { return q.count() == 2 })
	time.Sleep(50 * time.Millisecond)
	if n := q.count(); n != 2 {
		t.Fatalf("rule fired %d times, want 2", n)
	}
}

type recordingQueuer struct {
	mu sync.Mutex
	n  int
}

func (q *recordingQueuer) Enqueue(mqttevents.Notice) error {
	q.mu.Lock()
	q.n++
	q.mu.Unlock()
	return nil
}

func (q *recordingQueuer) count() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.n
}

// A token without an explicit role that declares the capability is warned
// about once per connection.
func TestEntityUntaggedTokenWarning(t *testing.T) {
	eh := newEntityHarness(t, true)
	c := newTestWSClient("untagged")
	c.roleUntagged = true
	c.setSurfaceCapable(true)
	eh.gw.helloEntities(c, true)
	eh.gw.helloEntities(c, true)
	if n := strings.Count(eh.logs.String(), "a token with no role is controlling home devices"); n != 1 {
		t.Fatalf("%d warnings", n)
	}
	tagged := newTestWSClient("tagged")
	tagged.setSurfaceCapable(true)
	eh.gw.helloEntities(tagged, true)
	if n := strings.Count(eh.logs.String(), "a token with no role"); n != 1 {
		t.Fatalf("tagged token warned: %d", n)
	}
}

// One warning at startup when the policy table refuses home taps.
func TestHomePolicyWarning(t *testing.T) {
	eh := newEntityHarness(t, true)
	eh.gw.warnHomePolicy()
	if strings.Contains(eh.logs.String(), "tool_policy refuses home device taps") {
		t.Fatal("warned with the default table")
	}
	eh.setPolicy(map[string]policy.Decision{"home.lock": policy.Ask, "home.cover": policy.Deny})
	eh.gw.warnHomePolicy()
	logs := eh.logs.String()
	if strings.Count(logs, "tool_policy refuses home device taps") != 1 ||
		!strings.Contains(logs, "home.lock.unlock=ask") || !strings.Contains(logs, "home.cover.open=deny") || !strings.Contains(logs, "tool_policy.classes") {
		t.Fatalf("logs:\n%s", logs)
	}
}

func homeTestConfig(home config.HomeConfig) *config.Config {
	return &config.Config{
		MQTT: config.MQTTConfig{Enabled: true, Topics: []string{"acme/other/#"}, BufferMaxAge: 3600, BufferMaxEvents: 10, BufferMaxTopics: 10},
		Home: home,
	}
}

// Wiring happens before the MQTT service starts: the feed-only
// subscriptions and the observer are in place, so the retained device list
// the broker sends on subscribe is not missed.
func TestHomeWiredBeforeMQTTStarts(t *testing.T) {
	cfg := homeTestConfig(config.HomeConfig{Enabled: true, Zigbee2MQTT: &entities.Z2MConfig{},
		Mappings: []entities.MappingConfig{{ID: "sensor.water_flow", Topic: "acme/water/state", Path: "flow"}}})
	gw, _, _ := newTestGatewayWithRouter(t)
	gw.logger = slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
	gw.mqttService = mqtt.NewService(cfg.MQTT)
	gw.initHomeEntities(cfg)
	if gw.homeEntities == nil {
		t.Fatal("home devices not built")
	}
	t.Cleanup(gw.stopHomeEntities)
	if gw.actionMQTT.guard == nil {
		t.Fatal("the direct-publish guard is not installed with a zigbee2mqtt source")
	}
	if got := gw.mqttService.FeedSubscriptions(); strings.Join(got, ",") != "zigbee2mqtt/#,acme/water/state" {
		t.Fatalf("feed subscriptions %v", got)
	}
	// The retained device list arrives first on subscribe.
	gw.mqttService.InjectForTest(mqtt.Event{Topic: "zigbee2mqtt/bridge/devices", Payload: []byte(entityDevicesJSON), Timestamp: time.Now(), Retained: true})
	if _, ok := gw.homeEntities.reg.Get("light.kitchen_ceiling"); !ok {
		t.Fatal("retained bridge/devices did not reach the source")
	}
	if len(gw.mqttService.Topics()) != 0 {
		t.Fatal("feed-only traffic reached the MQTT tool's buffer")
	}
}

// Without a home section nothing is built or subscribed.
func TestHomeAbsentChangesNothing(t *testing.T) {
	cfg := homeTestConfig(config.HomeConfig{})
	gw, _, _ := newTestGatewayWithRouter(t)
	gw.mqttService = mqtt.NewService(cfg.MQTT)
	gw.initHomeEntities(cfg)
	if gw.homeEntities != nil || len(gw.mqttService.FeedSubscriptions()) != 0 || gw.actionMQTT.guard != nil {
		t.Fatal("home devices built without home.enabled")
	}
	gw.stopHomeEntities()
}

// The alarm code reaches neither the standard library logger (and so not
// slog's default either) nor the debug-log ring buffer.
func TestEntityCodeNotInStdLogOrRing(t *testing.T) {
	var std bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&std)
	defer log.SetOutput(orig)
	eh := newEntityHarness(t, true)
	eh.gw.ringBuffer = debuglog.NewRingBuffer(debuglog.DefaultCapacity)
	c := eh.client(t, "owner", eh.key)
	r := eh.command(t, c, entityCmd("ec_1", "alarm_control_panel.house", "disarm", "", "", ""))
	tok, _ := r["confirm_token"].(string)
	eh.command(t, c, entityCmd("ec_2", "alarm_control_panel.house", "disarm", "", tok, alarmCode))
	if strings.Contains(std.String(), alarmCode) {
		t.Fatalf("code in the standard log:\n%s", std.String())
	}
	for _, e := range eh.gw.ringBuffer.Last(1000) {
		b, _ := json.Marshal(e)
		if strings.Contains(string(b), alarmCode) {
			t.Fatalf("code in the debug ring: %s", b)
		}
	}
}

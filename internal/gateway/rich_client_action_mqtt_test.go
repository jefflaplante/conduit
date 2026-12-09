package gateway

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"conduit/internal/policy"
	"conduit/internal/ratelimit"
	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

func wantAck(t *testing.T, c *Client, action string) {
	t.Helper()
	msg := waitFrame(t, c)
	if msg["type"] != "surface_ack" || msg["action_id"] != action || msg["ok"] != true {
		t.Fatalf("got %v, want surface_ack for %s", msg, action)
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
	if r := recs[0]; r.Class != "home.mqtt.publish" || r.Origin != "tap" || r.Decision != policy.Allow ||
		!strings.HasPrefix(r.Purpose, "result=published ") || strings.Contains(r.Purpose, "TOGGLE") {
		t.Fatalf("audit record = %+v", r)
	}
}

// The policy record keeps the topic exactly as published, although the
// engine lower-cases its target; the gateway's own fields come first, so a
// topic cannot forge them and a clip cannot cut them off.
func TestTapAuditKeepsTheExactTopic(t *testing.T) {
	h := newTapHarness(t)
	c := h.owner()
	h.tap(c, "desk")
	wantAck(t, c, "desk")
	if pubs := h.mqtt.published(); len(pubs) != 1 || pubs[0].topic != deskTopic {
		t.Fatalf("published %+v", pubs)
	}
	recs := h.audit.records()
	if len(recs) != 1 {
		t.Fatalf("audit = %+v", recs)
	}
	want := `result=published action=desk payload_bytes=2 topic_bytes=20 client="" topic="` + deskTopic + `"`
	if recs[0].Purpose != want {
		t.Fatalf("purpose = %q, want %q", recs[0].Purpose, want)
	}

	// A topic that tries to read like gateway fields, on a refused tap.
	forged := "home/x result=published action=x"
	long := "home/" + strings.Repeat("a", surface.MaxMQTTTopicBytes-len("home/"))
	h = newTapHarness(t)
	h.mqtt.set(func(st *types.MQTTServiceStatus) {
		st.Connected = false
		st.ApprovalExemptTopics = append(st.ApprovalExemptTopics, forged, long)
	})
	if _, err := h.gw.surface.Apply(h.key, &surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{
		ID: "odd", Root: surface.Node{"type": "stack", "children": []interface{}{
			homeAction("forged", forged, "ON"),
			homeAction("long", long, "ON"),
		}},
	}}); err != nil {
		t.Fatal(err)
	}
	c = h.owner()
	h.tap(c, "forged")
	wantError(t, c, "mqtt_unavailable")
	h.tap(c, "long")
	wantError(t, c, "mqtt_unavailable")
	recs = h.audit.records()
	if len(recs) != 2 {
		t.Fatalf("audit = %+v", recs)
	}
	p := recs[0].Purpose
	if !strings.HasPrefix(p, "result=mqtt_unavailable action=forged ") || !strings.HasSuffix(p, `topic="`+forged+`"`) {
		t.Fatalf("forged purpose = %q", p)
	}
	if i := strings.Index(p, "result="); p[i:i+len("result=mqtt_unavailable")] != "result=mqtt_unavailable" {
		t.Fatalf("the first result= in %q is not the real outcome", p)
	}
	p = recs[1].Purpose
	if !strings.HasPrefix(p, "result=mqtt_unavailable action=long payload_bytes=2 topic_bytes=256 client=") {
		t.Fatalf("long-topic purpose lost its leading fields: %q", p)
	}
}

func TestTapOnHomeTilePublishesWithoutATurn(t *testing.T) {
	h := newTapHarness(t)
	h.putHome(t, &surface.Widget{ID: "lights", Title: "Lights", Root: homeAction("home_desk", lampTopic, "ON")})
	c := h.owner()
	c.setHomeCapable(true)
	h.tap(c, "home_desk")
	wantAck(t, c, "home_desk")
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
		setup  func(t *testing.T, h *tapHarness, c *Client)
	}{
		{"action without mqtt", "ask", nil},
		{"topic needs approval", "fan", nil},
		{"publish not allowed", "lamp", func(_ *testing.T, h *tapHarness, _ *Client) {
			h.mqtt.set(func(st *types.MQTTServiceStatus) { st.PublishAllowed = false })
		}},
		{"approval required, no exemptions", "lamp", func(_ *testing.T, h *tapHarness, _ *Client) {
			h.mqtt.set(func(st *types.MQTTServiceStatus) { st.ApprovalExemptTopics = nil })
		}},
		{"zero-value status", "lamp", func(_ *testing.T, h *tapHarness, _ *Client) {
			h.mqtt.set(func(st *types.MQTTServiceStatus) { *st = types.MQTTServiceStatus{} })
		}},
		{"no MQTT service", "lamp", func(_ *testing.T, h *tapHarness, _ *Client) {
			h.gw.actionMQTT.svc = nil
		}},
		{"non-owner connection", "lamp", func(_ *testing.T, _ *tapHarness, c *Client) {
			c.Owner = false
			c.UserID = "user1"
		}},
		{"same id with another binding on the session", "lamp", func(t *testing.T, h *tapHarness, _ *Client) {
			if _, err := h.gw.surface.Apply(h.key, &surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{
				ID: "dup", Root: homeAction("lamp", lampTopic, "OFF"),
			}}); err != nil {
				t.Fatal(err)
			}
		}},
		{"home tile and canvas disagree", "lamp", func(t *testing.T, h *tapHarness, c *Client) {
			c.setHomeCapable(true)
			h.putHome(t, &surface.Widget{ID: "lights", Title: "Lights", Root: homeAction("lamp", lampTopic, "OFF")})
		}},
		{"hidden home tile", "hidden_btn", func(t *testing.T, h *tapHarness, c *Client) {
			c.setHomeCapable(true)
			h.putHome(t, &surface.Widget{ID: "gone", Title: "Gone", Hidden: true, Root: homeAction("hidden_btn", lampTopic, "ON")})
		}},
		{"dismissed home tile", "closed_btn", func(t *testing.T, h *tapHarness, c *Client) {
			c.setHomeCapable(true)
			h.gw.surface.SetRefreshScheduler(nopRefresher{})
			h.putHome(t, &surface.Widget{ID: "closed", Title: "Closed",
				Refresh: &surface.Refresh{Every: "1d", Instructions: "Keep it current"},
				Root:    homeAction("closed_btn", lampTopic, "ON")})
			if _, kept, err := h.gw.surface.DismissHome("closed"); err != nil || !kept {
				t.Fatalf("dismiss: kept=%v err=%v", kept, err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTapHarness(t)
			c := h.owner()
			if tc.setup != nil {
				tc.setup(t, h, c)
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
	wantAck(t, c, "fan")
	if h.turns(t) != 0 {
		t.Fatal("approval off: a turn was made")
	}
}

// A client that is not shown the home screen cannot reach a home tile's
// action at all: the existing stale_action answer, no publish, no turn.
func TestTapOnHomeTileFromANonHomeClient(t *testing.T) {
	h := newTapHarness(t)
	h.putHome(t, &surface.Widget{ID: "lights", Title: "Lights", Root: homeAction("home_only", lampTopic, "ON")})
	c := h.owner() // surface capable, not home capable
	h.tap(c, "home_only")
	wantError(t, c, "stale_action")
	if len(h.mqtt.published()) != 0 || h.turns(t) != 0 || len(h.audit.records()) != 0 {
		t.Fatal("a tap on an unseen home tile did something")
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
		{"publish times out", "mqtt_failed", func(h *tapHarness) {
			h.mqtt.mu.Lock()
			h.mqtt.err = context.DeadlineExceeded
			h.mqtt.mu.Unlock()
		}},
		{"guard refuses", "mqtt_refused", func(h *tapHarness) {
			h.gw.actionMQTT.guard = func(topic string, _ []byte) error {
				if topic == lampTopic {
					return errors.New("entity is tier locked")
				}
				return nil
			}
		}},
		{"policy denies", "mqtt_refused", func(h *tapHarness) { h.setPolicy(policy.Deny) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTapHarness(t)
			tc.setup(h)
			c := h.owner()
			h.tap(c, "lamp")
			msg := waitFrame(t, c)
			if msg["type"] != "error_response" || msg["code"] != tc.code {
				t.Fatalf("got %v, want error_response %s", msg, tc.code)
			}
			if tc.name == "publish times out" {
				text, _ := msg["message"].(string)
				if !strings.Contains(text, "may still reach") || !strings.Contains(text, "do not retry") {
					t.Fatalf("timeout text = %q", text)
				}
			}
			if pubs := h.mqtt.published(); len(pubs) != 0 {
				t.Fatalf("published %+v", pubs)
			}
			if h.turns(t) != 0 || h.storedMessages(t) != 0 {
				t.Fatal("a refused tap made a turn")
			}
			recs := h.audit.records()
			if len(recs) != 1 || !strings.HasPrefix(recs[0].Purpose, "result="+tc.code+" ") {
				t.Fatalf("audit = %+v, want one record with result=%s", recs, tc.code)
			}
		})
	}
}

func TestTapFollowsThePolicyTable(t *testing.T) {
	// ask: the tap becomes a turn, where the tool's approval applies; the
	// decision is recorded.
	h := newTapHarness(t)
	h.setPolicy(policy.Ask)
	c := h.owner()
	h.tap(c, "lamp")
	if h.turns(t) != 1 || len(h.mqtt.published()) != 0 {
		t.Fatalf("ask: %d turns, %d publishes; want a turn and no publish", h.turns(t), len(h.mqtt.published()))
	}
	if recs := h.audit.records(); len(recs) != 1 || recs[0].Decision != policy.Ask || !strings.HasPrefix(recs[0].Purpose, "result=turn_policy_ask ") {
		t.Fatalf("ask: audit = %+v", recs)
	}
	noFrame(t, c)

	// allow, named in the table.
	h = newTapHarness(t)
	h.setPolicy(policy.Allow)
	c = h.owner()
	h.tap(c, "lamp")
	wantAck(t, c, "lamp")
	if recs := h.audit.records(); len(recs) != 1 || recs[0].Decision != policy.Allow || recs[0].Rule != "class:home.mqtt" {
		t.Fatalf("allow: audit = %+v", recs)
	}

	// Tool policy off (no engine): allow, the exemption gate still
	// applies, and only the log line is written.
	h = newTapHarness(t)
	h.gw.actionMQTT.audit = nil
	c = h.owner()
	h.tap(c, "lamp")
	wantAck(t, c, "lamp")
	h.tap(c, "fan")
	if h.turns(t) != 1 || len(h.mqtt.published()) != 1 || len(h.audit.records()) != 0 {
		t.Fatalf("policy off: %d turns, %d publishes, %d records", h.turns(t), len(h.mqtt.published()), len(h.audit.records()))
	}
}

func TestTapRateLimitIsPerTopic(t *testing.T) {
	h := newTapHarness(t)
	h.frozenLimits()
	c := h.owner()
	// Two buttons on one topic share its allowance.
	for i := 0; i < directPerTopicBurst; i++ {
		action := "lamp"
		if i%2 == 1 {
			action = "lamp_on"
		}
		h.tap(c, action)
		wantAck(t, c, action)
	}
	h.tap(c, "lamp_on")
	wantError(t, c, "rate_limited")
	// Hammering the limited topic must not drain the shared bucket.
	for i := 0; i < 3*directGlobalBurst; i++ {
		h.tap(c, "lamp")
		wantError(t, c, "rate_limited")
	}
	h.tap(c, "desk")
	wantAck(t, c, "desk")
	if pubs := h.mqtt.published(); len(pubs) != directPerTopicBurst+1 {
		t.Fatalf("published %d, want %d", len(pubs), directPerTopicBurst+1)
	}
	if h.turns(t) != 0 {
		t.Fatal("a limited tap made a turn")
	}
}

func TestTapGlobalLimit(t *testing.T) {
	h := newTapHarness(t)
	h.frozenLimits()
	// A per-topic allowance larger than the global one, so the global
	// bucket is the limit.
	roomy := ratelimit.NewTokenBuckets(10*directGlobalBurst, directPerTopicRate, directMaxTopicKeys)
	roomy.SetClock(func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) })
	h.gw.actionMQTT.perTopic = roomy
	c := h.owner()
	for i := 0; i < directGlobalBurst; i++ {
		h.tap(c, "lamp")
		wantAck(t, c, "lamp")
	}
	h.tap(c, "desk")
	wantError(t, c, "rate_limited")
	if n := len(h.mqtt.published()); n != directGlobalBurst {
		t.Fatalf("published %d, want %d", n, directGlobalBurst)
	}
}

func TestTapWhileDrainingIsDeclined(t *testing.T) {
	h := newTapHarness(t)
	h.gw.shutdownMgr = NewShutdownManager(h.gw.logger, h.gw)
	h.gw.shutdownMgr.state.Store(int32(StateDraining))
	c := h.owner()
	for _, action := range []string{"lamp", "fan", "ask"} {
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
	// Only the tap that would have been a direct publish is recorded; the
	// non-exempt topic and the plain action are not.
	recs := h.audit.records()
	if len(recs) != 1 || !strings.HasPrefix(recs[0].Purpose, "result=draining action=lamp ") {
		t.Fatalf("audit = %+v, want one draining record for lamp", recs)
	}
}

// A drain that begins after the publish was scheduled is caught by the
// check inside the publish goroutine.
func TestDrainAfterThePublishWasScheduled(t *testing.T) {
	h := newTapHarness(t)
	c := h.owner()
	plan := h.gw.planDirectPublish(c, h.key, tapMessage(h.key, "lamp"))
	if !plan.direct() {
		t.Fatalf("plan = %+v, want a direct publish", plan)
	}
	h.gw.shutdownMgr = NewShutdownManager(h.gw.logger, h.gw)
	h.gw.shutdownMgr.state.Store(int32(StateDraining))
	h.gw.sendDirectPublish(context.Background(), plan.ev, plan.svc, directQoS(plan.st))
	if msg := waitFrame(t, c); msg["type"] != "system" {
		t.Fatalf("got %v, want the restarting notice", msg)
	}
	if len(h.mqtt.published()) != 0 {
		t.Fatal("published after the drain began")
	}
	if recs := h.audit.records(); len(recs) != 1 || !strings.HasPrefix(recs[0].Purpose, "result=draining ") {
		t.Fatalf("audit = %+v", recs)
	}
}

func TestTapQoSIsClamped(t *testing.T) {
	h := newTapHarness(t)
	h.mqtt.set(func(st *types.MQTTServiceStatus) { st.QoS = 7 })
	c := h.owner()
	h.tap(c, "lamp")
	wantAck(t, c, "lamp")
	if pubs := h.mqtt.published(); len(pubs) != 1 || pubs[0].qos != 0 {
		t.Fatalf("published %+v, want QoS 0", pubs)
	}
	for q := byte(0); q <= 2; q++ {
		if got := directQoS(types.MQTTServiceStatus{QoS: q}); got != q {
			t.Errorf("directQoS(%d) = %d", q, got)
		}
	}
}

package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"conduit/internal/focus"
	"conduit/internal/principal"
	"conduit/internal/protocol"
)

func focusGateway(t *testing.T) (*Gateway, *fakeAPNs) {
	t.Helper()
	gw, f := pushGateway(t)
	gw.initFocus()
	t.Cleanup(gw.stopFocus)
	return gw, f
}

func focusReady() focus.State {
	return focus.State{Phase: focus.Focus, State: focus.Ready, Length: 1_500_000, Span: 1_500_000,
		Day: time.Now().UTC().Format("2006-01-02"), FocusMin: 25, ShortBreakMin: 5, LongBreakMin: 15}
}

func focusRunning(left time.Duration) focus.State {
	s := focusReady()
	s.State, s.EndsAt = focus.Running, time.Now().Add(left).UnixMilli()
	return s
}

func focusUpdate(op string, base int64, s focus.State) *protocol.FocusUpdate {
	return &protocol.FocusUpdate{RequestID: "r-" + op, OpID: "op-id-" + op, BaseRev: base, ActedAt: time.Now().UnixMilli(),
		DeviceID: "install-mac1", State: s}
}

func TestFocusHelloAndWhoMayUseIt(t *testing.T) {
	gw, _ := focusGateway(t)
	o := newTestWSClient("o")
	addClient(gw, o)
	gw.handleClientHello(o, &protocol.ClientHello{Client: "aegis", Capabilities: []string{protocol.CapabilityFocusV1}})
	if f := nextOfType(t, o, "focus_state"); f["rev"] != float64(0) || f["state"] != nil || f["now"] == float64(0) {
		t.Fatalf("first state = %v", f)
	}
	for name, change := range map[string]func(*Client){
		"automation": func(c *Client) { c.Owner = false },
		"member": func(c *Client) {
			c.Owner = false
			c.principal = principal.Principal{ID: "m_kid", Kind: principal.KindMember}
		},
	} {
		c := newTestWSClient(name)
		change(c)
		addClient(gw, c)
		gw.handleClientHello(c, &protocol.ClientHello{Client: "aegis", Capabilities: []string{protocol.CapabilityFocusV1}})
		if gw.focusOffered(c) || c.FocusCapable() {
			t.Fatalf("%s may use the timer", name)
		}
		drainFrames(t, c)
		gw.handleFocusUpdate(context.Background(), c, focusUpdate("0000", 0, focusReady()))
		if f := nextOfType(t, c, "focus_result"); f["code"] != "not_allowed" {
			t.Fatalf("%s: %v", name, f)
		}
	}
	// A client that never said focus.v1 is sent nothing.
	old := pushClient(t, gw, "old")
	gw.handleFocusUpdate(context.Background(), o, focusUpdate("0001", 0, focusReady()))
	if got := framesOfType(drainFrames(t, old), "focus_state"); len(got) != 0 {
		t.Fatalf("an old client was sent %v", got)
	}
}

func TestFocusUpdateFansOutAndRefusesAStaleChange(t *testing.T) {
	gw, _ := focusGateway(t)
	ctx := context.Background()
	mac := pushClient(t, gw, "mac", protocol.CapabilityFocusV1)
	phone := pushClient(t, gw, "phone", protocol.CapabilityFocusV1)

	run := focusRunning(25 * time.Minute)
	gw.handleFocusUpdate(ctx, mac, focusUpdate("0001", 0, run))
	if f := nextOfType(t, mac, "focus_result"); f["ok"] != true || f["rev"] != float64(1) || f["request_id"] != "r-0001" {
		t.Fatalf("result = %v", f)
	}
	f := nextOfType(t, phone, "focus_state")
	if s := f["state"].(map[string]interface{}); f["rev"] != float64(1) || f["by"] != "install-mac1" || f["op_id"] != "op-id-0001" ||
		s["state"] != "running" || s["ends_at"] != float64(run.EndsAt) {
		t.Fatalf("state = %v", f)
	}
	if left := drainFrames(t, mac); len(left) != 0 {
		t.Fatalf("the mac was echoed %v", left)
	}
	// The phone acts on what it knew before.
	gw.handleFocusUpdate(ctx, phone, focusUpdate("0002", 0, focusReady()))
	f = nextOfType(t, phone, "focus_result")
	if f["code"] != "conflict" || f["rev"] != float64(1) || f["state"].(map[string]interface{})["state"] != "running" {
		t.Fatalf("conflict = %v", f)
	}
	// The same change twice is one.
	gw.handleFocusUpdate(ctx, mac, focusUpdate("0001", 0, run))
	if f := nextOfType(t, mac, "focus_result"); f["ok"] != true || f["rev"] != float64(1) {
		t.Fatalf("repeat = %v", f)
	}
	if left := drainFrames(t, phone); len(left) != 0 {
		t.Fatalf("a repeat was fanned out: %v", left)
	}
	// Nonsense changes nothing.
	bad := focusUpdate("0003", 1, run)
	bad.State.FocusMin = 999
	gw.handleFocusUpdate(ctx, mac, bad)
	if f := nextOfType(t, mac, "focus_result"); f["code"] != "invalid_request" {
		t.Fatalf("invalid = %v", f)
	}
	noID := focusUpdate("0004", 1, run)
	noID.DeviceID = "no spaces allowed"
	gw.handleFocusUpdate(ctx, mac, noID)
	if f := nextOfType(t, mac, "focus_result"); f["code"] != "invalid_request" {
		t.Fatalf("invalid id = %v", f)
	}
}

func TestFocusRateLimit(t *testing.T) {
	gw, _ := focusGateway(t)
	c := pushClient(t, gw, "mac", protocol.CapabilityFocusV1)
	last := ""
	for i := 0; i < 40; i++ {
		gw.handleFocusUpdate(context.Background(), c, focusUpdate("same", 0, focusReady()))
		last, _ = nextOfType(t, c, "focus_result")["code"].(string)
	}
	if last != "rate_limited" {
		t.Fatalf("last = %q", last)
	}
}

func phoneToken(kind, token string) *protocol.FocusActivityToken {
	return &protocol.FocusActivityToken{RequestID: "t", DeviceID: "install-ios1", Kind: kind, Token: token,
		Environment: "sandbox", Topic: testPushTopic}
}

func TestFocusActivityTokenAndPushes(t *testing.T) {
	gw, apns := focusGateway(t)
	ctx := context.Background()
	phone := pushClient(t, gw, "phone", protocol.CapabilityFocusV1, protocol.CapabilityPushV1)
	long := strings.Repeat("CD", 80)
	for code, change := range map[string]func(*protocol.FocusActivityToken){
		"invalid_request":         func(m *protocol.FocusActivityToken) { m.Token = "zz" },
		"unsupported_topic":       func(m *protocol.FocusActivityToken) { m.Topic = "com.example.other" },
		"unsupported_environment": func(m *protocol.FocusActivityToken) { m.Environment = "production" },
	} {
		m := phoneToken("start", long)
		change(m)
		gw.handleFocusActivityToken(ctx, phone, m)
		if f := nextOfType(t, phone, "focus_result"); f["code"] != code {
			t.Fatalf("%s: %v", code, f)
		}
	}
	gw.handleFocusActivityToken(ctx, phone, phoneToken("start", long))
	if f := nextOfType(t, phone, "focus_result"); f["ok"] != true {
		t.Fatalf("token: %v", f)
	}

	mac := pushClient(t, gw, "mac", protocol.CapabilityFocusV1)
	// In front, the phone shows it itself.
	phone.mu.Lock()
	phone.pushActive = true
	phone.mu.Unlock()
	gw.handleFocusUpdate(ctx, mac, focusUpdate("0001", 0, focusRunning(25*time.Minute)))
	time.Sleep(focusPushDelay)
	apns.none(t)
	gw.handleFocusUpdate(ctx, mac, focusUpdate("0002", 1, focusReady()))
	time.Sleep(focusPushDelay)
	apns.none(t)
	// Behind, it is told, once for changes made in one breath.
	phone.mu.Lock()
	phone.pushActive = false
	phone.mu.Unlock()
	gw.handleFocusUpdate(ctx, mac, focusUpdate("0003", 2, focusRunning(5*time.Minute)))
	more := focusRunning(10 * time.Minute)
	gw.handleFocusUpdate(ctx, mac, focusUpdate("0004", 3, more))
	r := apns.next(t)
	if r.Token != strings.ToLower(long) || !strings.Contains(string(r.Payload), `"event":"start"`) ||
		r.Expiration.UnixMilli() != time.UnixMilli(more.EndsAt).Add(time.Hour).UnixMilli() {
		t.Fatalf("%+v %s", r, r.Payload)
	}
	time.Sleep(focusPushDelay)
	apns.none(t)
}

// Time is up on the Mac and nobody answers: the phone says so, once, also
// when the gateway was restarted in between.
func TestFocusUnansweredAcrossARestart(t *testing.T) {
	gw, apns := focusGateway(t)
	ctx := context.Background()
	phone := pushClient(t, gw, "phone", protocol.CapabilityFocusV1)
	gw.handleFocusActivityToken(ctx, phone, phoneToken("update", testPushToken))
	mac := pushClient(t, gw, "mac", protocol.CapabilityFocusV1)
	gw.handleFocusUpdate(ctx, mac, focusUpdate("0001", 0, focusRunning(-focusUnansweredAfter+900*time.Millisecond)))
	apns.next(t) // the change itself
	gw.stopFocus()
	time.Sleep(time.Second)
	apns.none(t)

	gw.initFocus()
	r := apns.next(t)
	if !strings.Contains(string(r.Payload), "PUSH_FOCUS_DONE_TITLE") {
		t.Fatalf("%s", r.Payload)
	}
	gw.stopFocus()
	gw.initFocus()
	apns.none(t)
}

func TestFocusAnsweredOrLateIsNotAlerted(t *testing.T) {
	gw, apns := focusGateway(t)
	ctx := context.Background()
	phone := pushClient(t, gw, "phone", protocol.CapabilityFocusV1)
	gw.handleFocusActivityToken(ctx, phone, phoneToken("update", testPushToken))
	mac := pushClient(t, gw, "mac", protocol.CapabilityFocusV1)
	// Answered in time.
	gw.handleFocusUpdate(ctx, mac, focusUpdate("0001", 0, focusRunning(-focusUnansweredAfter+600*time.Millisecond)))
	gw.handleFocusUpdate(ctx, mac, focusUpdate("0002", 1, focusReady()))
	if r := apns.next(t); !strings.Contains(string(r.Payload), `"event":"end"`) {
		t.Fatalf("%s", r.Payload)
	}
	time.Sleep(700 * time.Millisecond)
	apns.none(t)
	// Found long after.
	gw.handleFocusActivityToken(ctx, phone, phoneToken("update", testPushToken))
	gw.handleFocusUpdate(ctx, mac, focusUpdate("0003", 2, focusRunning(-10*time.Minute)))
	if r := apns.next(t); strings.Contains(string(r.Payload), "alert") {
		t.Fatalf("%s", r.Payload)
	}
	apns.none(t)
}

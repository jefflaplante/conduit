package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/push"
	"conduit/internal/push/apns"
	"conduit/internal/ratelimit"
)

// fakeAPNs records requests and answers 200.
type fakeAPNs struct {
	mu   sync.Mutex
	reqs []apns.Request
	sent chan apns.Request
}

func newFakeAPNs() *fakeAPNs { return &fakeAPNs{sent: make(chan apns.Request, 16)} }

func (f *fakeAPNs) Send(_ context.Context, r apns.Request) (apns.Response, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, r)
	f.mu.Unlock()
	f.sent <- r
	return apns.Response{Status: 200, APNsID: "a"}, nil
}
func (f *fakeAPNs) Environment() apns.Environment { return apns.Sandbox }
func (f *fakeAPNs) KeyID() string                 { return "KEY1234567" }
func (f *fakeAPNs) HoldToken()                    {}
func (f *fakeAPNs) Close()                        {}

func (f *fakeAPNs) next(t *testing.T) apns.Request {
	t.Helper()
	select {
	case r := <-f.sent:
		return r
	case <-time.After(3 * time.Second):
		t.Fatal("no push was sent")
		return apns.Request{}
	}
}

func (f *fakeAPNs) none(t *testing.T) {
	t.Helper()
	select {
	case r := <-f.sent:
		t.Fatalf("unexpected push: %s", r.Payload)
	case <-time.After(150 * time.Millisecond):
	}
}

const testPushTopic = "com.example.aegis.ios"

var testPushToken = strings.Repeat("ab", 32)

func pushGateway(t *testing.T) (*Gateway, *fakeAPNs) {
	t.Helper()
	gw, _ := newTestGatewayWithSessions(t)
	gw.config.Push = config.PushConfig{Enabled: true, APNs: config.PushAPNsConfig{TeamID: "ABCDE12345", Topics: []string{testPushTopic}}}
	f := newFakeAPNs()
	gw.push = push.New(push.Options{
		Store: push.NewStore(gw.sessions.DB()), Senders: []push.Sender{f}, Presence: pushPresence{gw},
		CollapseKey: []byte("test-collapse-key"), Logger: gw.logger,
	})
	t.Cleanup(gw.push.Close)
	gw.pushRegRate = ratelimit.NewTokenBuckets(6, 6.0/3600, 1024)
	return gw, f
}

func pushClient(t *testing.T, gw *Gateway, id string, caps ...string) *Client {
	t.Helper()
	c := newTestWSClient(id)
	c.TokenID = "tok_" + id
	addClient(gw, c)
	gw.handleClientHello(c, &protocol.ClientHello{Client: "aegis", Capabilities: caps})
	drainFrames(t, c)
	return c
}

func registerFrame(token string) *protocol.PushRegister {
	return &protocol.PushRegister{RequestID: "r1", DeviceID: "install-0001", Platform: "ios", Topic: testPushTopic,
		Environment: "sandbox", Token: token, DeviceName: "Phone\x00 ", AppVersion: "1.0"}
}

func TestPushHelloAndSupports(t *testing.T) {
	gw, _ := pushGateway(t)
	owner := pushClient(t, gw, "o", protocol.CapabilityPushV1)
	if !owner.PushCapable() {
		t.Fatal("the owner's push.v1 connection is not push capable")
	}
	member := newTestWSClient("m")
	member.Owner = false
	member.principal = principal.Principal{ID: "m_kid", Kind: principal.KindMember}
	addClient(gw, member)
	gw.handleClientHello(member, &protocol.ClientHello{Client: "aegis", Capabilities: []string{protocol.CapabilityPushV1}})
	if member.PushCapable() || gw.pushOffered(member) {
		t.Fatal("push offered to someone who is not a registered member")
	}
	gw.handlePushRegister(context.Background(), member, registerFrame(testPushToken))
	if f := nextOfType(t, member, "push_result"); f["code"] != "not_allowed" {
		t.Fatalf("member register = %v", f)
	}
	gw.push.Close()
	gw.push = nil
	if gw.pushOffered(owner) {
		t.Fatal("push offered with the provider off")
	}
}

func TestPushRegisterValidates(t *testing.T) {
	gw, _ := pushGateway(t)
	c := pushClient(t, gw, "o", protocol.CapabilityPushV1)
	ctx := context.Background()
	for name, tc := range map[string]struct {
		mut  func(*protocol.PushRegister)
		code string
	}{
		"bad token":   {func(r *protocol.PushRegister) { r.Token = "zz" }, "invalid_request"},
		"short token": {func(r *protocol.PushRegister) { r.Token = "abcd" }, "invalid_request"},
		"topic":       {func(r *protocol.PushRegister) { r.Topic = "com.example.other" }, "unsupported_topic"},
		"environment": {func(r *protocol.PushRegister) { r.Environment = "production" }, "unsupported_environment"},
		"platform":    {func(r *protocol.PushRegister) { r.Platform = "android" }, "invalid_request"},
		"install id":  {func(r *protocol.PushRegister) { r.DeviceID = "x" }, "invalid_request"},
		"unknown env": {func(r *protocol.PushRegister) { r.Environment = "dev" }, "invalid_request"},
	} {
		gw.pushRegRate = ratelimit.NewTokenBuckets(6, 6.0/3600, 1024)
		r := registerFrame(testPushToken)
		tc.mut(r)
		gw.handlePushRegister(ctx, c, r)
		if f := nextOfType(t, c, "push_result"); f["code"] != tc.code || f["ok"] != false {
			t.Errorf("%s: %v", name, f)
		}
	}
	devs, _ := gw.push.Store().List(ctx, "")
	if len(devs) != 0 {
		t.Fatalf("a refused registration was stored: %+v", devs)
	}

	gw.handlePushRegister(ctx, c, registerFrame(strings.ToUpper(testPushToken)))
	if f := nextOfType(t, c, "push_result"); f["ok"] != true || f["device_id"] != "install-0001" || f["environment"] != "sandbox" {
		t.Fatalf("register = %v", f)
	}
	devs, _ = gw.push.Store().List(ctx, "")
	if len(devs) != 1 || devs[0].Token != testPushToken || devs[0].Principal != principal.OwnerID ||
		devs[0].AuthTokenID != "tok_o" || devs[0].DeviceName != "Phone" {
		t.Fatalf("stored = %+v", devs)
	}

	// The person turned notifications off on the device.
	off := false
	r := registerFrame(testPushToken)
	r.Authorized = &off
	gw.handlePushRegister(ctx, c, r)
	if f := nextOfType(t, c, "push_result"); f["ok"] != true {
		t.Fatalf("unauthorized register = %v", f)
	}
	if devs, _ = gw.push.Store().List(ctx, ""); len(devs) != 0 {
		t.Fatalf("device kept after notifications were turned off: %+v", devs)
	}
}

func TestPushRegisterRateLimited(t *testing.T) {
	gw, _ := pushGateway(t)
	c := pushClient(t, gw, "o", protocol.CapabilityPushV1)
	for i := 0; i < 7; i++ {
		gw.handlePushRegister(context.Background(), c, registerFrame(testPushToken))
		f := nextOfType(t, c, "push_result")
		if i < 6 && f["ok"] != true {
			t.Fatalf("register %d = %v", i, f)
		}
		if i == 6 && f["code"] != "rate_limited" {
			t.Fatalf("register past the limit = %v", f)
		}
	}
}

// A question goes to the phone only while no app is in front; a tap is
// resolved to the thread over the app's own connection.
func TestPushQuestionPresenceAndResolve(t *testing.T) {
	gw, f := pushGateway(t)
	ctx := context.Background()
	phone := pushClient(t, gw, "phone", protocol.CapabilityPushV1)
	gw.handlePushRegister(ctx, phone, registerFrame(testPushToken))
	nextOfType(t, phone, "push_result")

	gw.handlePushPresence(phone, &protocol.PushPresence{State: protocol.PushActive})
	gw.pushTurnFinished(principal.Owner, "ws_session_1", true, time.Now(), false)
	f.none(t)

	gw.handlePushPresence(phone, &protocol.PushPresence{State: protocol.PushInactive})
	// A connection that does not speak push.v1 counts as looking.
	other := pushClient(t, gw, "tui")
	gw.pushTurnFinished(principal.Owner, "ws_session_1", true, time.Now(), false)
	f.none(t)
	gw.ws.ClientMu.Lock()
	delete(gw.ws.Clients, other.ID)
	gw.ws.ClientMu.Unlock()

	// A short reply whose starter is still there is not pushed at all.
	gw.pushTurnFinished(principal.Owner, "ws_session_1", false, time.Now(), false)
	f.none(t)

	gw.pushTurnFinished(principal.Owner, "ws_session_1", true, time.Now(), false)
	req := f.next(t)
	if req.Topic != testPushTopic || req.Token != testPushToken {
		t.Fatalf("request = %+v", req)
	}
	if strings.Contains(string(req.Payload), "ws_session_1") {
		t.Fatalf("payload names the session: %s", req.Payload)
	}
	var p struct {
		C struct {
			K string `json:"k"`
			N string `json:"n"`
		} `json:"c"`
	}
	if err := json.Unmarshal(req.Payload, &p); err != nil || p.C.K != "question" || p.C.N == "" {
		t.Fatalf("payload = %s (%v)", req.Payload, err)
	}
	gw.handlePushResolve(phone, &protocol.PushResolve{RequestID: "q", NID: p.C.N})
	if r := nextOfType(t, phone, "push_resolved"); r["found"] != true || r["kind"] != "question" || r["request_id"] != "q" {
		t.Fatalf("resolved = %v", r)
	}
	gw.handlePushResolve(phone, &protocol.PushResolve{RequestID: "q2", NID: "0000"})
	if r := nextOfType(t, phone, "push_resolved"); r["found"] != false {
		t.Fatalf("unknown nid = %v", r)
	}
}

func TestPushTokenRevocationDropsDevices(t *testing.T) {
	gw, _ := pushGateway(t)
	c := pushClient(t, gw, "o", protocol.CapabilityPushV1)
	gw.handlePushRegister(context.Background(), c, registerFrame(testPushToken))
	nextOfType(t, c, "push_result")
	gw.handleTokenRevocation("tok_o")
	if devs, _ := gw.push.Store().List(context.Background(), ""); len(devs) != 0 {
		t.Fatalf("devices survived the revoke: %+v", devs)
	}
}

func TestPushStatusCheck(t *testing.T) {
	gw, _ := pushGateway(t)
	c, ok := gw.pushCheck()
	if !ok || c.State != "ok" || c.Detail != "devices: 0" {
		t.Fatalf("check = %+v %v", c, ok)
	}
	gw.pushKeyErrs = map[apns.Environment]string{apns.Production: "key file not found"}
	if c, _ = gw.pushCheck(); c.State != "warn" || !strings.Contains(c.Detail, "production") {
		t.Fatalf("check with a missing key = %+v", c)
	}
	gw.push.Close()
	gw.push = nil
	if c, _ = gw.pushCheck(); c.State != "crit" {
		t.Fatalf("check with no provider = %+v", c)
	}
	gw.config.Push.Enabled = false
	if _, ok := gw.pushCheck(); ok {
		t.Fatal("check shown with push off")
	}
}

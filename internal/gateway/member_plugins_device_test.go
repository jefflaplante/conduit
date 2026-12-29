package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/auth"
	"conduit/internal/config"
	"conduit/internal/members"
	"conduit/internal/middleware"
	"conduit/internal/policy"
	"conduit/internal/protocol"
)

func newMemberDeviceHarness(t *testing.T, change ...func([]config.PluginEntry)) *memberPluginHarness {
	t.Helper()
	h := newMemberPluginHarness(t, append([]func([]config.PluginEntry){func(es []config.PluginEntry) {
		for i := range es[:2] { // log and diary
			es[i].Ingest = &config.PluginIngest{Tool: "add"}
			es[i].Query = &config.PluginQuery{Tool: "show"}
			es[i].DeviceTools = []string{"add", "env", "slow", "crash", "paths"}
		}
		es[2].Query = &config.PluginQuery{Tool: "now"} // sky, shared
		es[3].Query = &config.PluginQuery{Tool: "now"} // priv, the owner's only
	}}, change...)...)
	h.switchOn("m_alice", "log", "diary", "sky")
	h.switchOn("m_bob", "log")
	h.accept("m_alice", "log")
	h.accept("m_bob", "log")
	return h
}

type deviceRequest struct {
	token  string // owner, automation, none, or a member's id
	id     string // the token's id, "" = tok-<token>
	header string // "" = the token's own principal, "-" = none
	path   string
	body   string
	ctx    context.Context
}

func (h *memberPluginHarness) device(q deviceRequest) (int, string) {
	h.t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/api/plugins/"+q.path, bytes.NewBufferString(q.body))
	if q.ctx != nil {
		r = r.WithContext(q.ctx)
	}
	meta := map[string]string{auth.MetadataKeyRole: q.token}
	who := q.token
	if strings.HasPrefix(q.token, "m_") {
		var err error
		if meta, err = auth.MemberTokenMetadata(q.token); err != nil {
			h.t.Fatal(err)
		}
	}
	if q.id == "" {
		q.id = "tok-" + q.token
	}
	if q.token != "none" {
		r = r.WithContext(context.WithValue(r.Context(), middleware.AuthContextKey,
			&middleware.AuthInfo{TokenID: q.id, ClientName: "Phone of " + who, Metadata: meta}))
	}
	if q.header == "" {
		q.header = who
	}
	if q.header != "-" {
		r.Header.Set(pluginPrincipalHeader, q.header)
	}
	w := httptest.NewRecorder()
	limitRequestBody(http.HandlerFunc(h.gw.handlePluginPost), config.PluginIngestMaxBytes).ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

func (h *memberPluginHarness) deviceLog(who, plugin string) string {
	h.t.Helper()
	code, body := h.device(deviceRequest{token: who, path: plugin + "/query", body: "{}"})
	if code != http.StatusOK {
		h.t.Fatalf("%s query %s: %d %s", who, plugin, code, body)
	}
	var out struct{ Log, At string }
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		h.t.Fatal(err)
	}
	if who != "owner" && strings.Contains(out.At, h.root) {
		h.t.Errorf("%s is told where files are: %s", who, body)
	}
	return strings.TrimSpace(out.Log)
}

// The owner and two members on the same plugin: every endpoint, each with
// every token, and with a request that says it is someone else's.
func TestMemberDevice_EachTheirOwnInstance(t *testing.T) {
	h := newMemberDeviceHarness(t)
	people := []string{"owner", "m_alice", "m_bob"}
	for _, who := range people {
		for _, path := range []string{"log/ingest", "log/call/add"} {
			if code, body := h.device(deviceRequest{token: who, path: path, body: `{"line":"` + who + `-line"}`}); code != http.StatusOK {
				t.Fatalf("%s %s: %d %s", who, path, code, body)
			}
		}
	}
	for _, who := range people {
		if got, want := h.deviceLog(who, "log"), who+"-line "+who+"-line"; got != want {
			t.Errorf("%s reads %q, want %q", who, got, want)
		}
	}

	// A token never reaches another's records, whatever the request says.
	before := map[string]string{}
	for _, who := range people {
		before[who] = h.deviceLog(who, "log")
	}
	for _, token := range people {
		for _, meant := range people {
			if token == meant {
				continue
			}
			for _, path := range []string{"log/ingest", "log/query", "log/call/add"} {
				code, body := h.device(deviceRequest{token: token, header: meant, path: path, body: `{"line":"crossed"}`})
				if code != http.StatusForbidden || !strings.Contains(body, "not_allowed") {
					t.Errorf("%s's token with %s's records, %s: %d %s", token, meant, path, code, body)
				}
			}
		}
	}
	// Nothing in the body counts either.
	h.device(deviceRequest{token: "m_bob", path: "log/ingest", body: `{"line":"bob-again","principal":"m_alice","context":{"principal":"owner"}}`})
	before["m_bob"] += " bob-again"
	for _, who := range people {
		if got := h.deviceLog(who, "log"); got != before[who] {
			t.Errorf("%s's log is now %q, was %q", who, got, before[who])
		}
	}

	// Only what each has.
	for _, c := range []struct {
		token, path string
		code        int
	}{
		{"m_alice", "diary/ingest", 200}, // her own
		{"m_bob", "diary/ingest", 404},   // not switched on
		{"m_alice", "sky/query", 404},    // shared: no device endpoint
		{"owner", "sky/query", 200},
		{"m_alice", "priv/query", 404},
		{"m_alice", "nothing/query", 404},
		{"m_alice", "log/call/show", 404},  // not a device tool
		{"m_alice", "log/call/paths", 404}, // never a member's
		{"automation", "log/ingest", 403},
		{"none", "log/ingest", 403},
	} {
		if code, body := h.device(deviceRequest{token: c.token, path: c.path, body: `{"line":"x"}`}); code != c.code {
			t.Errorf("%s %s: %d %s, want %d", c.token, c.path, code, body, c.code)
		}
	}
	_, unknown := h.device(deviceRequest{token: "m_alice", path: "nothing/query", body: `{}`})
	if _, body := h.device(deviceRequest{token: "m_alice", path: "priv/query", body: `{}`}); body != unknown {
		t.Errorf("a member can tell that a plugin exists: %s", body)
	}

	// An app that does not say whose records it sends: as before for the
	// owner, refused for a member.
	if code, _ := h.device(deviceRequest{token: "owner", header: "-", path: "log/query", body: `{}`}); code != 200 {
		t.Errorf("owner without the header: %d", code)
	}
	if code, body := h.device(deviceRequest{token: "m_alice", header: "-", path: "log/query", body: `{}`}); code != 403 || !strings.Contains(body, "update the app") {
		t.Errorf("member without the header: %d %s", code, body)
	}
}

// The owner's endpoints that act on the whole gateway stay the owner's.
func TestMemberDevice_NotTheOwnersEndpoints(t *testing.T) {
	h := newMemberDeviceHarness(t)
	for _, path := range []string{"redraw", "reload"} {
		if code, _ := h.device(deviceRequest{token: "m_alice", path: path, body: `{}`}); code != http.StatusForbidden {
			t.Errorf("%s: %d", path, code)
		}
	}
}

func TestMemberDevice_SwitchConsentAndRemoval(t *testing.T) {
	h := newMemberDeviceHarness(t)
	try := func(want int, when string) {
		t.Helper()
		for _, path := range []string{"log/ingest", "log/query", "log/call/add"} {
			if code, body := h.device(deviceRequest{token: "m_alice", path: path, body: `{"line":"x"}`}); code != want {
				t.Errorf("%s, %s: %d %s, want %d", when, path, code, body, want)
			}
		}
	}
	try(200, "on")
	h.command("m_alice", "/plugins withdraw log")
	try(404, "withdrawn")
	h.accept("m_alice", "log")
	try(200, "accepted again")
	h.switchOn("m_alice")
	try(404, "switched off")
	h.switchOn("m_alice", "log")
	wireEdit(t, h.root, func(f *members.File) {
		if err := f.SetDisabled("m_alice", true, time.Now()); err != nil {
			t.Fatal(err)
		}
	})
	try(403, "disabled")
}

// A call that is running when the member loses the plugin is stopped, and
// a full set of processes is an answer to try again.
func TestMemberDevice_StoppedAndBusy(t *testing.T) {
	h := newMemberDeviceHarness(t)
	h.deviceLog("m_alice", "log")
	done := make(chan int, memberPluginSlotsEach)
	for i := range memberPluginSlotsEach {
		go func() {
			code, _ := h.device(deviceRequest{token: "m_alice", id: "slow" + string(rune('a'+i)), path: "log/call/slow", body: `{}`})
			done <- code
		}()
	}
	waitFor(t, 10*time.Second, "both slots taken", func() bool { return len(h.gw.memberPlugins.all) == memberPluginSlotsEach })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, _, _, err := h.gw.memberPlugins.enterOwn(ctx, "m_alice", "log")
	if status, code, _ := memberDeviceRefusal(err); status != 429 || code != ingestCodeRateLimited {
		t.Errorf("busy: %v", err)
	}
	if got := h.deviceLog("m_bob", "log"); got != "" { // bob has slots of his own
		t.Errorf("bob: %q", got)
	}
	h.switchOn("m_alice")
	h.gw.memberPlugins.sweep()
	for range memberPluginSlotsEach {
		select {
		case code := <-done:
			if code != http.StatusNotFound {
				t.Errorf("stopped call answered %d", code)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the call was not stopped")
		}
	}
	if _, err := os.Stat(filepath.Join(h.dir("m_alice", "log"), "slept")); err == nil {
		t.Error("the plugin ran to its end")
	}
}

func TestMemberDevice_LimitsPolicyAndErrors(t *testing.T) {
	h := newMemberDeviceHarness(t, func(es []config.PluginEntry) {
		es[1].Ingest.MaxBytes = 1024
		es[1].MemberTools = []string{"show"}
	})
	if code, body := h.device(deviceRequest{token: "m_alice", path: "log/call/crash", body: `{"x":"words"}`}); code != 502 || strings.Contains(body, "words") || strings.Contains(body, h.root) {
		t.Errorf("crash: %d %s", code, body)
	}
	if code, body := h.device(deviceRequest{token: "m_alice", path: "log/call/env", body: `{}`}); code != 422 || strings.Contains(body, h.root) {
		t.Errorf("the plugin's reason: %d %s", code, body)
	}
	// member_tools holds for devices too.
	if code, _ := h.device(deviceRequest{token: "m_alice", path: "diary/ingest", body: `{"line":"x"}`}); code != 404 {
		t.Errorf("ingest outside member_tools: %d", code)
	}
	if code, _ := h.device(deviceRequest{token: "owner", path: "diary/ingest", body: `{"line":"` + strings.Repeat("x", 2000) + `"}`}); code != 413 {
		t.Errorf("too large: %d", code)
	}

	// The policy judges a member's upload, and the record says who.
	rec := &memPolicyRecorder{}
	h.gw.actionMQTT.audit = policy.New(config.ToolPolicyConfig{Classes: map[string]string{"plugin.log.add": "ask"}}.Resolve(nil), rec)
	if code, _ := h.device(deviceRequest{token: "m_alice", path: "log/ingest", body: `{"line":"private words"}`}); code != 403 {
		t.Errorf("policy ask: %d", code)
	}
	raw, _ := json.Marshal(rec.recs)
	if s := string(raw); !strings.Contains(s, `"m_alice"`) || strings.Contains(s, "private words") {
		t.Errorf("policy record: %s", s)
	}
	h.gw.actionMQTT.audit = nil

	// Buckets are per token.
	limited := false
	for range pluginIngestBurst + 5 {
		code, _ := h.device(deviceRequest{token: "m_alice", path: "log/ingest", body: `not json`})
		limited = limited || code == 429
	}
	if !limited {
		t.Error("alice is not limited")
	}
	if code, _ := h.device(deviceRequest{token: "m_bob", path: "log/ingest", body: `{"line":"x"}`}); code != 200 {
		t.Errorf("bob pays for alice: %d", code)
	}
}

// gateway_info names the plugins, and follows the switch and the answer
// while the member is connected.
func TestMemberDevice_GatewayInfoFollows(t *testing.T) {
	h := newMemberDeviceHarness(t)
	c := newMemberWSClient("c1", "m_alice")
	c.Send = make(chan []byte, 128)
	addClient(h.gw, c)
	plugins := func() string {
		return strings.Join(h.gw.gatewayInfo(c).Plugins, " ")
	}
	if got := plugins(); got != "log diary" {
		t.Fatalf("plugins: %q", got)
	}
	h.gw.sendGatewayInfo(c)
	drainFrames(t, c)
	wireTicks(h.gw, 3)
	drainFrames(t, c)
	last := func(when, want string) {
		t.Helper()
		wireTicks(h.gw, 3)
		var got any
		for _, f := range drainFrames(t, c) {
			if f["type"] == string(protocol.TypeGatewayInfo) {
				got = f["plugins"]
			}
		}
		raw, _ := json.Marshal(got)
		if s := strings.Join(strings.FieldsFunc(string(raw), func(r rune) bool { return strings.ContainsRune(`[]",`, r) }), " "); s != want {
			t.Errorf("%s: %q, want %q", when, s, want)
		}
	}
	h.command("m_alice", "/plugins withdraw log")
	last("withdrawn", "diary")
	h.accept("m_alice", "log")
	last("accepted", "log diary")
	h.switchOn("m_alice", "log")
	last("diary switched off", "log")
}

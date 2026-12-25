package gateway

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"conduit/internal/auth"
	"conduit/internal/config"
	"conduit/internal/middleware"
	"conduit/internal/monitoring"
	"conduit/internal/plugins"
)

// postAny posts through the handler of everything under /api/plugins/.
func (h *ingestHarness) postAny(role, path, body string) *httptest.ResponseRecorder {
	h.t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
	if role != "" {
		info := &middleware.AuthInfo{TokenID: "tok-" + role, ClientName: "Phone one",
			Metadata: map[string]string{auth.MetadataKeyRole: role}}
		r = r.WithContext(context.WithValue(r.Context(), middleware.AuthContextKey, info))
	}
	w := httptest.NewRecorder()
	limitRequestBody(http.HandlerFunc(h.gw.handlePluginPost), config.PluginIngestMaxBytes).ServeHTTP(w, r)
	return w
}

func deviceTools(names ...string) func(*config.PluginEntry) {
	return func(e *config.PluginEntry) { e.Ingest, e.DeviceTools = nil, names }
}

const callPath = "/api/plugins/acme/call/"

func TestPluginCall(t *testing.T) {
	h := newIngestHarness(t, nil, deviceTools("ingest", "peek"))
	before := monitoring.Perf().PluginIngest.At(monitoring.IngestOK).Value()
	// A write tool is judged and recorded as an upload is.
	w := h.postAny(auth.RoleOwner, callPath+"ingest", `{"merge":"m-4711"}`)
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"stored":2,"store_id":"s-1"}` {
		t.Fatalf("status %d body %q", w.Code, w.Body.String())
	}
	recs := h.audit.records()
	if len(recs) != 1 || recs[0].Class != "plugin.acme.ingest" || recs[0].Origin != "device" || recs[0].Principal != "owner" ||
		strings.Contains(recs[0].Purpose, "4711") {
		t.Fatalf("policy records = %+v", recs)
	}
	// A read tool is not judged.
	if w := h.postAny(auth.RoleOwner, callPath+"peek", `{}`); w.Code != http.StatusOK {
		t.Fatalf("status %d body %q", w.Code, w.Body.String())
	}
	if n := len(h.audit.records()); n != 1 {
		t.Fatalf("a read left a policy record: %d", n)
	}
	calls := h.calls()
	if len(calls) != 2 || calls[0].Tool != "ingest" || calls[1].Tool != "peek" || calls[0].Args["merge"] != "m-4711" ||
		calls[1].Context.Origin != plugins.OriginDevice || calls[1].Context.Client != "Phone one" {
		t.Fatalf("calls = %+v", calls)
	}
	if got := monitoring.Perf().PluginIngest.At(monitoring.IngestOK).Value(); got != before+2 {
		t.Fatalf("ok counter moved by %d", got-before)
	}
}

func TestPluginCallRefusals(t *testing.T) {
	h := newIngestHarness(t, nil, deviceTools("ingest"))
	for _, c := range []struct {
		name, role, path, body string
		status                 int
		code                   string
	}{
		{"no token", "", callPath + "ingest", `{}`, http.StatusForbidden, "not_allowed"},
		{"automation token", auth.RoleAutomation, callPath + "ingest", `{}`, http.StatusForbidden, "not_allowed"},
		{"member token", auth.RoleMember, callPath + "ingest", `{}`, http.StatusForbidden, "not_allowed"},
		{"a tool that is not listed", auth.RoleOwner, callPath + "peek", `{}`, http.StatusNotFound, "not_found"},
		{"no such tool", auth.RoleOwner, callPath + "nosuch", `{}`, http.StatusNotFound, "not_found"},
		{"a tool named as an endpoint", auth.RoleOwner, callPath + "query", `{}`, http.StatusNotFound, "not_found"},
		{"no such plugin", auth.RoleOwner, "/api/plugins/nosuch/call/ingest", `{}`, http.StatusNotFound, "not_found"},
		{"not an object", auth.RoleOwner, callPath + "ingest", `[1]`, http.StatusBadRequest, "invalid_request"},
		{"too large", auth.RoleOwner, callPath + "ingest", `{"p":"` + strings.Repeat("x", config.PluginIngestDefaultBytes) + `"}`, http.StatusRequestEntityTooLarge, "too_large"},
		{"the ingest endpoint stays shut", auth.RoleOwner, ingestPath, `{}`, http.StatusNotFound, "not_found"},
	} {
		if w := h.postAny(c.role, c.path, c.body); w.Code != c.status || ingestCode(t, w) != c.code {
			t.Errorf("%s: status %d body %s, want %d %s", c.name, w.Code, w.Body.String(), c.status, c.code)
		}
	}
	if n := len(h.calls()); n != 0 {
		t.Fatalf("the plugin was called %d times", n)
	}
	if w := h.postAny(auth.RoleOwner, callPath+"ingest", `{"k":"refuse"}`); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "record 2 has no start") {
		t.Errorf("status %d body %s", w.Code, w.Body.String())
	}
	for _, p := range []string{callPath, "/api/plugins/acme/call", callPath + "ingest/x", "/api/plugins//call/ingest"} {
		if w := h.postAny(auth.RoleOwner, p, `{}`); w.Code != http.StatusNotFound {
			t.Errorf("%s: status %d", p, w.Code)
		}
	}
	w := httptest.NewRecorder()
	h.gw.handlePluginPost(w, httptest.NewRequest(http.MethodGet, callPath+"ingest", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: status %d", w.Code)
	}
}

func TestPluginCallSharesIngestLimits(t *testing.T) {
	for _, decision := range []string{"deny", "ask"} {
		h := newIngestHarness(t, map[string]string{"plugin.acme.ingest": decision}, deviceTools("ingest"))
		if w := h.postAny(auth.RoleOwner, callPath+"ingest", `{}`); w.Code != http.StatusForbidden || len(h.calls()) != 0 {
			t.Fatalf("%s: status %d, %d calls", decision, w.Code, len(h.calls()))
		}
	}
	h := newIngestHarness(t, nil, func(e *config.PluginEntry) { e.Ingest.MaxBytes, e.DeviceTools = 64, []string{"ingest"} })
	if w := h.postAny(auth.RoleOwner, callPath+"ingest", `{"p":"`+strings.Repeat("x", 80)+`"}`); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over the entry's max_bytes: status %d", w.Code)
	}
	h.gw.shutdownMgr = NewShutdownManager(h.gw.logger, h.gw)
	h.gw.shutdownMgr.state.Store(int32(StateDraining))
	w := h.postAny(auth.RoleOwner, callPath+"ingest", `{}`)
	h.gw.shutdownMgr = nil
	if w.Code != http.StatusServiceUnavailable || ingestCode(t, w) != "draining" {
		t.Fatalf("draining: status %d", w.Code)
	}
}

// Calls and uploads do not use up each other's bucket.
func TestPluginCallHasItsOwnBucket(t *testing.T) {
	h := newIngestHarness(t, nil, func(e *config.PluginEntry) { e.DeviceTools = []string{"peek"} })
	for h.gw.pluginCall.limiter().Allow("tok-" + auth.RoleOwner) {
	}
	w := h.postAny(auth.RoleOwner, callPath+"peek", `{}`)
	if w.Code != http.StatusTooManyRequests || ingestCode(t, w) != "rate_limited" || w.Header().Get("Retry-After") == "" {
		t.Fatalf("status %d body %q", w.Code, w.Body.String())
	}
	if w := h.postAny(auth.RoleOwner, ingestPath, `{}`); w.Code != http.StatusOK {
		t.Fatalf("upload: status %d body %q", w.Code, w.Body.String())
	}
}

// A plugin that is stopped by its timeout is told apart from one that
// failed, with the setting that decides.
func TestPluginCallTimeout(t *testing.T) {
	h := newIngestHarness(t, nil, func(e *config.PluginEntry) {
		deviceTools("ingest")(e)
		e.TimeoutSeconds = 1
	})
	w := h.postAny(auth.RoleOwner, callPath+"ingest", `{"do":"hang"}`)
	if w.Code != http.StatusGatewayTimeout || ingestCode(t, w) != "plugin_timeout" ||
		!strings.Contains(w.Body.String(), "after 1 seconds, the timeout_seconds") {
		t.Fatalf("status %d body %q", w.Code, w.Body.String())
	}
	if w := h.postAny(auth.RoleOwner, callPath+"ingest", `{"do":"crash"}`); w.Code != http.StatusBadGateway {
		t.Fatalf("status %d body %q", w.Code, w.Body.String())
	}
}

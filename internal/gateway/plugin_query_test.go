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

	"conduit/internal/auth"
	"conduit/internal/config"
	"conduit/internal/middleware"
	"conduit/internal/monitoring"
	"conduit/internal/plugins"
	"conduit/internal/policy"
)

// A plugin that answers questions, as a shell script: every call request
// is appended to $ACME_DIR/calls. A question that says "refuse" is answered
// ok false, one that says "crash" exits non-zero, one that says "bare" gets
// no data, anything else gets two results.
const queryPlugin = `#!/bin/sh
D="$ACME_DIR"
case "$2" in
manifest) cat <<'JSON'
{"protocol":1,"name":"acme","version":"0.1","description":"Acme catalogue.",
 "tools":[{"name":"search","description":"Search the catalogue.","input_schema":{"type":"object"},"effect":"read"},
          {"name":"store","description":"Store an item.","input_schema":{"type":"object"},"effect":"write"}]}
JSON
;;
call)
  req=$(cat); echo "$req" >> "$D/calls"
  case "$req" in
  *refuse*) echo '{"ok":false,"error":"the code has 12 digits, not 5"}';;
  *crash*) echo "boom with the question in it" >&2; exit 3;;
  *bare*) echo '{"ok":true,"content":"Nothing."}';;
  *) echo '{"ok":true,"content":"Two.","data":{"results":[{"id":"a-1","name":"Acme oats"},{"id":"a-2","name":"Acme bran"}]}}';;
  esac
;;
*) exit 2;;
esac
`

type queryHarness struct {
	*listHarness
	dir string
}

// newQueryHarness loads the question plugin with entry changed by edit and
// the tool policy classes given.
func newQueryHarness(t *testing.T, classes map[string]string, edit func(*config.PluginEntry)) *queryHarness {
	t.Helper()
	h := &queryHarness{listHarness: newListHarness(t), dir: t.TempDir()}
	path := filepath.Join(h.dir, "acme")
	if err := os.WriteFile(path, []byte(queryPlugin), 0o700); err != nil {
		t.Fatal(err)
	}
	e := config.PluginEntry{Name: "acme", Path: path, Env: map[string]string{"ACME_DIR": h.dir},
		Query: &config.PluginQuery{Tool: "search"}}
	if edit != nil {
		edit(&e)
	}
	h.gw.actionMQTT.audit = policy.New(config.ToolPolicyConfig{Classes: classes}.Resolve(nil), h.audit)
	h.gw.plugins = plugins.Load(context.Background(), config.PluginsConfig{Entries: []config.PluginEntry{e}}, filepath.Join(h.dir, "data"), nil)
	if !h.gw.plugins[0].Loaded() {
		t.Fatalf("plugin not loaded: %v", h.gw.plugins[0].Err)
	}
	return h
}

// request builds a post of body as a token with role ("" = no token).
func (h *queryHarness) request(role, path, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
	if role != "" {
		info := &middleware.AuthInfo{TokenID: "tok-" + role, ClientName: "Phone one",
			Metadata: map[string]string{auth.MetadataKeyRole: role}}
		r = r.WithContext(context.WithValue(r.Context(), middleware.AuthContextKey, info))
	}
	return r
}

// serve answers r the way the gateway's route does.
func (h *queryHarness) serve(r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	limitRequestBody(http.HandlerFunc(h.gw.handlePluginPost), config.PluginIngestMaxBytes).ServeHTTP(w, r)
	return w
}

func (h *queryHarness) post(role, path, body string) *httptest.ResponseRecorder {
	h.t.Helper()
	return h.serve(h.request(role, path, body))
}

func (h *queryHarness) calls() []plugins.CallRequest {
	h.t.Helper()
	raw, err := os.ReadFile(filepath.Join(h.dir, "calls"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		h.t.Fatal(err)
	}
	var out []plugins.CallRequest
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var c plugins.CallRequest
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			h.t.Fatalf("call line %q: %v", line, err)
		}
		out = append(out, c)
	}
	return out
}

const queryPath = "/api/plugins/acme/query"

func TestPluginQueryAnswers(t *testing.T) {
	h := newQueryHarness(t, nil, nil)
	before := monitoring.Perf().PluginQuery.At(monitoring.IngestOK).Value()
	uploads := monitoring.Perf().PluginIngest.At(monitoring.IngestOK).Value()
	w := h.post(auth.RoleOwner, queryPath, `{"q":"oats","limit":2}`)
	want := `{"results":[{"id":"a-1","name":"Acme oats"},{"id":"a-2","name":"Acme bran"}]}`
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != want {
		t.Fatalf("status %d body %q", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content type %q", ct)
	}
	calls := h.calls()
	if len(calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(calls))
	}
	c := calls[0]
	if c.Tool != "search" || c.Context.Origin != plugins.OriginDevice || c.Context.Principal != "owner" || c.Context.Client != "Phone one" {
		t.Fatalf("call = %+v", c)
	}
	if c.Args["q"] != "oats" {
		t.Fatalf("args = %v", c.Args)
	}
	if got := monitoring.Perf().PluginQuery.At(monitoring.IngestOK).Value(); got != before+1 {
		t.Fatalf("ok counter moved by %d", got-before)
	}
	if got := monitoring.Perf().PluginIngest.At(monitoring.IngestOK).Value(); got != uploads {
		t.Fatalf("a query was counted as an upload")
	}
	// A read has no action class: nothing is put in the policy log.
	if recs := h.audit.records(); len(recs) != 0 {
		t.Fatalf("policy records = %+v", recs)
	}
	// A tool that gives no data answers an empty object.
	if w := h.post(auth.RoleOwner, queryPath, `{"q":"bare"}`); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{}` {
		t.Fatalf("no data: status %d body %q", w.Code, w.Body.String())
	}
}

func TestPluginQueryRefusals(t *testing.T) {
	h := newQueryHarness(t, nil, func(e *config.PluginEntry) { e.Query.MaxBytes = 64 })
	big := `{"q":"` + strings.Repeat("x", 80) + `"}`
	cases := []struct {
		name, role, path, body string
		status                 int
		code                   string
	}{
		{"no token", "", queryPath, `{}`, http.StatusForbidden, "not_allowed"},
		{"automation token", auth.RoleAutomation, queryPath, `{}`, http.StatusForbidden, "not_allowed"},
		{"member token", auth.RoleMember, queryPath, `{}`, http.StatusForbidden, "not_allowed"},
		{"unknown plugin", auth.RoleOwner, "/api/plugins/nosuch/query", `{}`, http.StatusNotFound, "not_found"},
		{"no ingest on this entry", auth.RoleOwner, "/api/plugins/acme/ingest", `{}`, http.StatusNotFound, "not_found"},
		{"not an object", auth.RoleOwner, queryPath, `[1,2]`, http.StatusBadRequest, "invalid_request"},
		{"null", auth.RoleOwner, queryPath, `null`, http.StatusBadRequest, "invalid_request"},
		{"too large", auth.RoleOwner, queryPath, big, http.StatusRequestEntityTooLarge, "too_large"},
		{"plugin refuses", auth.RoleOwner, queryPath, `{"q":"refuse"}`, http.StatusUnprocessableEntity, "plugin_failed"},
		{"plugin crashes", auth.RoleOwner, queryPath, `{"q":"crash"}`, http.StatusBadGateway, "plugin_failed"},
	}
	for _, c := range cases {
		w := h.post(c.role, c.path, c.body)
		if w.Code != c.status || ingestCode(t, w) != c.code {
			t.Errorf("%s: status %d body %s, want %d %s", c.name, w.Code, w.Body.String(), c.status, c.code)
		}
		if c.name == "plugin crashes" && strings.Contains(w.Body.String(), "boom") {
			t.Errorf("a crash's stderr reached the client: %s", w.Body.String())
		}
		if c.name == "plugin refuses" && !strings.Contains(w.Body.String(), "12 digits") {
			t.Errorf("the plugin's reason did not reach the device: %s", w.Body.String())
		}
	}
	// Only the two questions that got as far as the plugin were put to it.
	if n := len(h.calls()); n != 2 {
		t.Fatalf("calls = %d, want 2", n)
	}
	for _, p := range []string{"/api/plugins/acme", "/api/plugins/acme/query/x", "/api/plugins//query", "/api/plugins/query"} {
		if w := h.post(auth.RoleOwner, p, `{}`); w.Code != http.StatusNotFound {
			t.Errorf("%s: status %d", p, w.Code)
		}
	}
	w := h.serve(httptest.NewRequest(http.MethodGet, queryPath, nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: status %d", w.Code)
	}
}

func TestPluginQueryNoQueryTool(t *testing.T) {
	h := newQueryHarness(t, nil, func(e *config.PluginEntry) { e.Query = nil })
	w := h.post(auth.RoleOwner, queryPath, `{}`)
	if w.Code != http.StatusNotFound || ingestCode(t, w) != "not_found" {
		t.Fatalf("status %d body %s", w.Code, w.Body.String())
	}
	// A query tool the entry's tools list leaves out cannot be configured
	// (config validation), and one the manifest calls a write does not load.
	e := h.gw.plugins[0].Entry
	e.Query = &config.PluginQuery{Tool: "store"}
	if p := plugins.Load(context.Background(), config.PluginsConfig{Entries: []config.PluginEntry{e}}, "", nil)[0]; p.Loaded() {
		t.Fatal("a plugin whose query tool is a write tool loaded")
	}
}

// The tool policy table has no say over a query: a read tool has no action
// class, so neither a rule on the name a write tool would have nor a
// default of deny stops it, and nothing is recorded.
func TestPluginQueryIgnoresToolPolicy(t *testing.T) {
	for _, classes := range []map[string]string{
		{"plugin.acme.search": "deny"},
		{"plugin.acme.search": "ask"},
		{"plugin.*": "deny"},
	} {
		h := newQueryHarness(t, classes, nil)
		w := h.post(auth.RoleOwner, queryPath, `{"q":"oats"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("%v: status %d body %s", classes, w.Code, w.Body.String())
		}
		if n := len(h.calls()); n != 1 {
			t.Fatalf("%v: the plugin was called %d times", classes, n)
		}
		if recs := h.audit.records(); len(recs) != 0 {
			t.Fatalf("%v: policy records = %+v", classes, recs)
		}
	}
}

func TestPluginQueryRateLimitPerToken(t *testing.T) {
	h := newQueryHarness(t, nil, nil)
	for i := 0; i < pluginQueryBurst; i++ {
		if !h.gw.pluginQuery.limiter().Allow("tok-" + auth.RoleOwner) {
			t.Fatalf("bucket empty after %d", i)
		}
	}
	if pluginQueryBurst != 10 || pluginQueryPerSecond != 5 {
		t.Fatalf("bucket = %d then %v a second", pluginQueryBurst, pluginQueryPerSecond)
	}
	w := h.post(auth.RoleOwner, queryPath, `{"q":"oats"}`)
	if w.Code != http.StatusTooManyRequests || ingestCode(t, w) != "rate_limited" || w.Header().Get("Retry-After") == "" {
		t.Fatalf("status %d body %s", w.Code, w.Body.String())
	}
	if n := len(h.calls()); n != 0 {
		t.Fatalf("the plugin was called %d times", n)
	}
	// The bucket is the query endpoint's own: uploads are not charged.
	if !h.gw.pluginIngest.limiter().Allow("tok-" + auth.RoleOwner) {
		t.Fatal("queries emptied the ingest bucket")
	}
}

func TestPluginQueryDraining(t *testing.T) {
	h := newQueryHarness(t, nil, nil)
	h.gw.shutdownMgr = NewShutdownManager(h.gw.logger, h.gw)
	h.gw.shutdownMgr.state.Store(int32(StateDraining))
	w := h.post(auth.RoleOwner, queryPath, `{"q":"oats"}`)
	h.gw.shutdownMgr = nil
	if w.Code != http.StatusServiceUnavailable || ingestCode(t, w) != "draining" {
		t.Fatalf("status %d body %s", w.Code, w.Body.String())
	}
}

// A device that hung up is not answered and its question is not counted
// as a failure of the plugin.
func TestPluginQueryFollowsTheRequest(t *testing.T) {
	h := newQueryHarness(t, nil, nil)
	failed := monitoring.Perf().PluginQuery.At(monitoring.IngestPluginFailed).Value()
	r := h.request(auth.RoleOwner, queryPath, `{"q":"oats"}`)
	ctx, cancel := context.WithCancel(r.Context())
	cancel()
	w := h.serve(r.WithContext(ctx))
	if w.Body.Len() != 0 {
		t.Fatalf("an abandoned query was answered: %s", w.Body.String())
	}
	if got := monitoring.Perf().PluginQuery.At(monitoring.IngestPluginFailed).Value(); got != failed {
		t.Fatalf("an abandoned query was counted as a plugin failure")
	}
	if n := len(h.calls()); n != 0 {
		t.Fatalf("the plugin was called %d times", n)
	}
}

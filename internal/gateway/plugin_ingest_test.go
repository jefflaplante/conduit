package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"conduit/internal/auth"
	"conduit/internal/config"
	"conduit/internal/middleware"
	"conduit/internal/monitoring"
	"conduit/internal/plugins"
	"conduit/internal/policy"
)

// A plugin that takes uploads, as a shell script: every call request is
// appended to $ACME_DIR/calls. A body that says "refuse" is answered ok
// false, one that says "crash" exits non-zero, one that says "large" is
// answered with a data string of $ACME_DIR/size characters, anything else
// is stored.
const ingestPlugin = `#!/bin/sh
D="$ACME_DIR"
case "$2" in
manifest) cat <<'JSON'
{"protocol":1,"name":"acme","version":"0.1","description":"Acme readings.",
 "tools":[{"name":"ingest","description":"Store a batch.","input_schema":{"type":"object"},"effect":"write","changes":["today"]},
          {"name":"peek","description":"Peek.","input_schema":{"type":"object"},"effect":"read"}],
 "views":[{"name":"today","title":"Today","description":"Readings."}]}
JSON
;;
view) n=$(wc -l < "$D/calls" 2>/dev/null || echo 0)
  printf '{"ok":true,"title":"Acme","root":{"type":"text","value":"batches %s"}}\n' "$(echo $n)"
;;
call)
  req=$(cat); echo "$req" >> "$D/calls"
  printf '%s' "$CONDUIT_PLUGIN_DATA" > "$D/datadir"
  case "$req" in
  *refuse*) echo '{"ok":false,"error":"record 2 has no start"}';;
  *hang*) exec sleep 20;;
  *crash*) echo "boom with the body in it" >&2; exit 3;;
  *large*) printf '{"ok":true,"data":"'; head -c "$(cat "$D/size")" /dev/zero | tr '\000' x; printf '"}\n';;
  *) echo '{"ok":true,"content":"Stored.","data":{"stored":2,"store_id":"s-1"},"changed":["today"]}';;
  esac
;;
*) exit 2;;
esac
`

type ingestHarness struct {
	*listHarness
	dir string
}

// newIngestHarness loads the upload plugin with entry changed by edit and
// the tool policy classes given.
func newIngestHarness(t *testing.T, classes map[string]string, edit func(*config.PluginEntry)) *ingestHarness {
	t.Helper()
	h := &ingestHarness{listHarness: newListHarness(t), dir: t.TempDir()}
	path := filepath.Join(h.dir, "acme")
	if err := os.WriteFile(path, []byte(ingestPlugin), 0o700); err != nil {
		t.Fatal(err)
	}
	e := config.PluginEntry{Name: "acme", Path: path, Env: map[string]string{"ACME_DIR": h.dir},
		Tiles: []string{"today"}, Ingest: &config.PluginIngest{Tool: "ingest"}}
	if edit != nil {
		edit(&e)
	}
	h.gw.actionMQTT.audit = policy.New(config.ToolPolicyConfig{Classes: classes}.Resolve(nil), h.audit)
	h.gw.plugins = plugins.Load(context.Background(), config.PluginsConfig{Entries: []config.PluginEntry{e}}, filepath.Join(h.dir, "data"), nil)
	if !h.gw.plugins[0].Loaded() {
		t.Fatalf("plugin not loaded: %v", h.gw.plugins[0].Err)
	}
	h.gw.initPluginTiles()
	return h
}

// post sends body to the endpoint as a token with role ("" = no token).
func (h *ingestHarness) post(role, path, body string) *httptest.ResponseRecorder {
	h.t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
	if role != "" {
		info := &middleware.AuthInfo{TokenID: "tok-" + role, ClientName: "Phone one",
			Metadata: map[string]string{auth.MetadataKeyRole: role}}
		r = r.WithContext(context.WithValue(r.Context(), middleware.AuthContextKey, info))
	}
	w := httptest.NewRecorder()
	limitRequestBody(http.HandlerFunc(h.gw.handlePluginIngest), config.PluginIngestMaxBytes).ServeHTTP(w, r)
	return w
}

func (h *ingestHarness) calls() []plugins.CallRequest {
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

func ingestCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var e struct{ Code, Error string }
	if err := json.Unmarshal(w.Body.Bytes(), &e); err != nil {
		t.Fatalf("status %d body %q: %v", w.Code, w.Body.String(), err)
	}
	return e.Code
}

const ingestPath = "/api/plugins/acme/ingest"

func TestPluginIngestStoresABatch(t *testing.T) {
	h := newIngestHarness(t, nil, nil)
	before := monitoring.Perf().PluginIngest.At(monitoring.IngestOK).Value()
	w := h.post(auth.RoleOwner, ingestPath, `{"v":1,"batch_id":"b-1","daily":[{"type":"steps","sum":4200}]}`)
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"stored":2,"store_id":"s-1"}` {
		t.Fatalf("status %d body %q", w.Code, w.Body.String())
	}
	calls := h.calls()
	if len(calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(calls))
	}
	c := calls[0]
	if c.Tool != "ingest" || c.Context.Origin != plugins.OriginDevice || c.Context.Principal != "owner" || c.Context.Client != "Phone one" {
		t.Fatalf("call = %+v", c)
	}
	if c.Args["batch_id"] != "b-1" {
		t.Fatalf("args = %v", c.Args)
	}
	if got := monitoring.Perf().PluginIngest.At(monitoring.IngestOK).Value(); got != before+1 {
		t.Fatalf("ok counter moved by %d", got-before)
	}
	// The policy record names the plugin, the tool and the size, and
	// nothing from the body.
	recs := h.audit.records()
	if len(recs) != 1 {
		t.Fatalf("policy records = %d", len(recs))
	}
	r := recs[0]
	if r.Class != "plugin.acme.ingest" || r.Origin != "device" || r.Interactive || r.Principal != "owner" || r.Decision != policy.Allow {
		t.Fatalf("record = %+v", r)
	}
	if strings.Contains(r.Purpose, "4200") || strings.Contains(r.Purpose, "b-1") || !strings.Contains(r.Purpose, "bytes=") {
		t.Fatalf("purpose = %q", r.Purpose)
	}
	// The call reported its view changed: the tile is drawn again.
	h.gw.drawDirtyPluginTiles(context.Background())
	tile, ok := h.hub.HomeWidget("plugin.acme.today")
	if !ok || tile.Root["value"] != "batches 1" {
		t.Fatalf("tile = %v %v", ok, tile.Root)
	}
}

func TestPluginIngestRefusals(t *testing.T) {
	h := newIngestHarness(t, nil, func(e *config.PluginEntry) { e.Ingest.MaxBytes = 64 })
	big := `{"pad":"` + strings.Repeat("x", 80) + `"}`
	cases := []struct {
		name, role, path, body string
		status                 int
		code                   string
	}{
		{"no token", "", ingestPath, `{}`, http.StatusForbidden, "not_allowed"},
		{"automation token", auth.RoleAutomation, ingestPath, `{}`, http.StatusForbidden, "not_allowed"},
		{"member token", auth.RoleMember, ingestPath, `{}`, http.StatusForbidden, "not_allowed"},
		{"unknown plugin", auth.RoleOwner, "/api/plugins/nosuch/ingest", `{}`, http.StatusNotFound, "not_found"},
		{"not an object", auth.RoleOwner, ingestPath, `[1,2]`, http.StatusBadRequest, "invalid_request"},
		{"null", auth.RoleOwner, ingestPath, `null`, http.StatusBadRequest, "invalid_request"},
		{"too large", auth.RoleOwner, ingestPath, big, http.StatusRequestEntityTooLarge, "too_large"},
		{"plugin refuses", auth.RoleOwner, ingestPath, `{"k":"refuse"}`, http.StatusUnprocessableEntity, "plugin_failed"},
		{"plugin crashes", auth.RoleOwner, ingestPath, `{"k":"crash"}`, http.StatusBadGateway, "plugin_failed"},
	}
	for _, c := range cases {
		w := h.post(c.role, c.path, c.body)
		if w.Code != c.status || ingestCode(t, w) != c.code {
			t.Errorf("%s: status %d body %s, want %d %s", c.name, w.Code, w.Body.String(), c.status, c.code)
		}
		if c.name == "plugin crashes" && strings.Contains(w.Body.String(), "boom") {
			t.Errorf("a crash's stderr reached the client: %s", w.Body.String())
		}
		if c.name == "plugin refuses" && !strings.Contains(w.Body.String(), "record 2 has no start") {
			t.Errorf("the plugin's reason did not reach the device: %s", w.Body.String())
		}
	}
	// Only the two bodies that got as far as the plugin were handed to it.
	if n := len(h.calls()); n != 2 {
		t.Fatalf("calls = %d, want 2", n)
	}
	for _, p := range []string{"/api/plugins/acme", "/api/plugins/acme/ingest/x", "/api/plugins//ingest"} {
		if w := h.post(auth.RoleOwner, p, `{}`); w.Code != http.StatusNotFound {
			t.Errorf("%s: status %d", p, w.Code)
		}
	}
	r := httptest.NewRequest(http.MethodGet, ingestPath, nil)
	w := httptest.NewRecorder()
	h.gw.handlePluginIngest(w, r)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: status %d", w.Code)
	}
}

// The answer's data may be a whole megabyte: one just under the bound, and
// one exactly at it, come back byte for byte. One byte over is a protocol
// failure (502) and nothing of the answer reaches the device. The bound is
// the ingest path's alone: the same answer to an ordinary call is over the
// result document's megabyte.
func TestPluginIngestAnswerSize(t *testing.T) {
	h := newIngestHarness(t, nil, nil)
	// answer sets the size of the plugin's data, a JSON string: n bytes
	// with its quotes.
	answer := func(n int) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(h.dir, "size"), []byte(strconv.Itoa(n-2)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []int{plugins.MaxIngestDataBytes - 1, plugins.MaxIngestDataBytes} {
		answer(n)
		w := h.post(auth.RoleOwner, ingestPath, `{"k":"large"}`)
		want := `"` + strings.Repeat("x", n-2) + `"`
		if w.Code != http.StatusOK || w.Body.Len() != n || w.Body.String() != want {
			t.Fatalf("data of %d bytes: status %d, %d bytes back (whole: %v)", n, w.Code, w.Body.Len(), w.Body.String() == want)
		}
	}

	answer(plugins.MaxIngestDataBytes + 1)
	w := h.post(auth.RoleOwner, ingestPath, `{"k":"large"}`)
	if w.Code != http.StatusBadGateway || ingestCode(t, w) != "plugin_failed" || w.Body.Len() > 512 {
		t.Fatalf("data one byte over: status %d, %d bytes back", w.Code, w.Body.Len())
	}

	// Not for other callers: an agent's tool call keeps MaxResultBytes for
	// the whole document.
	answer(plugins.MaxIngestDataBytes - 1)
	_, err := h.gw.plugins[0].Call(context.Background(), "ingest", map[string]any{"k": "large"}, plugins.CallContext{Origin: plugins.OriginAgent})
	if err == nil || !strings.Contains(err.Error(), "printed more than") {
		t.Fatalf("an ordinary call with the same answer: %v", err)
	}
}

func TestPluginIngestNoIngestTool(t *testing.T) {
	h := newIngestHarness(t, nil, func(e *config.PluginEntry) { e.Ingest = nil })
	w := h.post(auth.RoleOwner, ingestPath, `{}`)
	if w.Code != http.StatusNotFound || ingestCode(t, w) != "not_found" {
		t.Fatalf("status %d body %s", w.Code, w.Body.String())
	}
}

func TestPluginIngestPolicy(t *testing.T) {
	for _, decision := range []string{"deny", "ask"} {
		h := newIngestHarness(t, map[string]string{"plugin.acme.ingest": decision}, nil)
		w := h.post(auth.RoleOwner, ingestPath, `{"v":1}`)
		if w.Code != http.StatusForbidden || ingestCode(t, w) != "not_allowed" {
			t.Fatalf("%s: status %d body %s", decision, w.Code, w.Body.String())
		}
		if n := len(h.calls()); n != 0 {
			t.Fatalf("%s: the plugin was called %d times", decision, n)
		}
	}
}

func TestPluginIngestRateLimitPerToken(t *testing.T) {
	h := newIngestHarness(t, nil, nil)
	for i := 0; i < pluginIngestBurst; i++ {
		if !h.gw.pluginIngest.limiter().Allow("tok-" + auth.RoleOwner) {
			t.Fatalf("bucket empty after %d", i)
		}
	}
	w := h.post(auth.RoleOwner, ingestPath, `{"v":1}`)
	if w.Code != http.StatusTooManyRequests || ingestCode(t, w) != "rate_limited" || w.Header().Get("Retry-After") == "" {
		t.Fatalf("status %d body %s", w.Code, w.Body.String())
	}
	if n := len(h.calls()); n != 0 {
		t.Fatalf("the plugin was called %d times", n)
	}
}

func TestPluginIngestDraining(t *testing.T) {
	h := newIngestHarness(t, nil, nil)
	h.gw.shutdownMgr = NewShutdownManager(h.gw.logger, h.gw)
	h.gw.shutdownMgr.state.Store(int32(StateDraining))
	w := h.post(auth.RoleOwner, ingestPath, `{"v":1}`)
	h.gw.shutdownMgr = nil
	if w.Code != http.StatusServiceUnavailable || ingestCode(t, w) != "draining" {
		t.Fatalf("status %d body %s", w.Code, w.Body.String())
	}
}

func TestPluginPrivateDataDir(t *testing.T) {
	h := newIngestHarness(t, nil, func(e *config.PluginEntry) { e.PrivateData = true })
	want := filepath.Join(h.dir, "data", "plugin-data", "acme")
	for _, d := range []string{filepath.Dir(want), want} {
		fi, err := os.Stat(d)
		if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
			t.Fatalf("%s: %v %v", d, fi, err)
		}
	}
	if w := h.post(auth.RoleOwner, ingestPath, `{"v":1}`); w.Code != http.StatusOK {
		t.Fatalf("status %d body %s", w.Code, w.Body.String())
	}
	got, err := os.ReadFile(filepath.Join(h.dir, "datadir"))
	if err != nil || string(got) != want {
		t.Fatalf("CONDUIT_PLUGIN_DATA = %q (%v), want %q", got, err, want)
	}
}

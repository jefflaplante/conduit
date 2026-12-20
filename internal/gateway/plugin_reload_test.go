package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/tools"
	"conduit/internal/tools/types"
)

// A second plugin with one read tool and one view, as a shell script.
const betaPlugin = `#!/bin/sh
case "$2" in
manifest) cat <<'JSON'
{"protocol":1,"name":"beta","version":"0.1","description":"Beta board.","guide":"Use beta_show.",
 "tools":[{"name":"show","description":"Show.","input_schema":{"type":"object"},"effect":"read"}],
 "views":[{"name":"board","title":"Board","description":"The board."}]}
JSON
;;
view) echo '{"ok":true,"title":"Beta board","root":{"type":"text","id":"t","value":"Hello"}}';;
call) cat >/dev/null; echo '{"ok":true,"content":"shown"}';;
*) exit 2;;
esac
`

const betaBoard = "plugin.beta.board"

// reloadHarness is the acme tile harness with a tool registry and a
// config file the gateway knows, approved.
type reloadHarness struct {
	*pluginTileHarness
	reg     *tools.Registry
	cfgPath string
	acme    config.PluginEntry
	beta    config.PluginEntry
}

func newReloadHarness(t *testing.T) *reloadHarness {
	t.Helper()
	h := &reloadHarness{pluginTileHarness: newPluginTileHarness(t, []string{"today"}, nil)}
	h.reg = tools.NewRegistry(config.ToolsConfig{Sandbox: config.SandboxConfig{WorkspaceDir: h.dir}})
	var ts []types.Tool
	for _, p := range h.gw.pluginList() {
		ts = append(ts, p.Tools()...)
	}
	h.reg.SetPluginTools(ts)
	h.reg.SetServices(&types.ToolServices{})
	h.gw.tools = h.reg
	h.acme = h.gw.pluginList()[0].Entry
	beta := filepath.Join(h.dir, "beta")
	if err := os.WriteFile(beta, []byte(betaPlugin), 0o700); err != nil {
		t.Fatal(err)
	}
	h.beta = config.PluginEntry{Name: "beta", Path: beta, Tiles: []string{"board"}}
	dataDir := filepath.Join(h.dir, "data")
	h.cfgPath = filepath.Join(h.dir, "config.json")
	h.writeConfig(h.acme)
	cfg, err := config.Parse(h.readConfig())
	if err != nil {
		t.Fatal(err)
	}
	h.gw.config = cfg
	if err := config.RecordApproved(h.cfgPath, approvedStateDir(dataDir), h.readConfig()); err != nil {
		t.Fatal(err)
	}
	h.gw.SetConfigPath(h.cfgPath)
	return h
}

// writeConfig writes a config file holding entries.
func (h *reloadHarness) writeConfig(entries ...config.PluginEntry) {
	h.t.Helper()
	doc, err := config.ParseDocument([]byte(`{"port": 19999, "data_dir": "` + filepath.Join(h.dir, "data") + `", "tools": {"enabled_tools": ["Read"], "max_tool_chains": 25}}`))
	if err != nil {
		h.t.Fatal(err)
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		h.t.Fatal(err)
	}
	var v interface{}
	if err := json.Unmarshal(raw, &v); err != nil {
		h.t.Fatal(err)
	}
	if _, _, err := doc.Set([]string{"plugins", "entries"}, v, false); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(h.cfgPath, doc.Bytes(), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *reloadHarness) readConfig() []byte {
	h.t.Helper()
	data, err := os.ReadFile(h.cfgPath)
	if err != nil {
		h.t.Fatal(err)
	}
	return data
}

func (h *reloadHarness) approve() {
	h.t.Helper()
	if err := config.RecordApproved(h.cfgPath, approvedStateDir(filepath.Join(h.dir, "data")), h.readConfig()); err != nil {
		h.t.Fatal(err)
	}
}

// waitTiles waits until the home screen has (or lacks) each tile.
func (h *reloadHarness) waitTiles(want map[string]bool) {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		ok := true
		for id, present := range want {
			if _, has := h.hub.HomeWidget(id); has != present {
				ok = false
			}
		}
		if ok {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("tiles never became %v", want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A reload of an approved config swaps the plugins in: the new plugin's
// tools are registered and its tile drawn, the removed one's tools and
// tile are gone, and the tile loop keeps running.
func TestPluginReloadSwapsPlugins(t *testing.T) {
	h := newReloadHarness(t)
	h.gw.startPluginTiles(context.Background())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		h.gw.stopPluginTiles(ctx)
	})
	h.waitTiles(map[string]bool{acmeToday: true})
	if !h.reg.IsToolEnabled("acme_complete") {
		t.Fatal("acme_complete not registered before the reload")
	}

	h.writeConfig(h.beta)
	h.approve()
	res, err := h.gw.ReloadPlugins(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(res.Loaded, ",") != "beta" || strings.Join(res.Added, ",") != "beta" ||
		strings.Join(res.Removed, ",") != "acme" || res.Tools != 1 || len(res.Failed) != 0 {
		t.Fatalf("result = %+v", res)
	}
	if h.reg.IsToolEnabled("acme_complete") || !h.reg.IsToolEnabled("beta_show") {
		t.Fatalf("tools after reload = %v", h.reg.PluginToolNames())
	}
	if !h.gw.pluginTilesRunning() {
		t.Fatal("the tile loop did not start again")
	}
	h.waitTiles(map[string]bool{acmeToday: false, betaBoard: true})
	if c := h.gw.currentConfig(); len(c.Plugins.Entries) != 1 || c.Plugins.Entries[0].Name != "beta" {
		t.Fatalf("running config plugins = %+v", c.Plugins)
	}

	// The same entries again: nothing added or removed, the manifest is
	// read again (a changed program is seen).
	res, err = h.gw.ReloadPlugins(context.Background())
	if err != nil || len(res.Added)+len(res.Removed)+len(res.Changed) != 0 || strings.Join(res.Loaded, ",") != "beta" {
		t.Fatalf("second reload = %+v, %v", res, err)
	}
}

// The file must be the approved one; other changed sections are named
// for a restart and not applied.
func TestPluginReloadNeedsApproval(t *testing.T) {
	h := newReloadHarness(t)
	h.writeConfig(h.acme, h.beta)
	if _, err := h.gw.ReloadPlugins(context.Background()); err == nil || !strings.Contains(err.Error(), "changed outside update_config") {
		t.Fatalf("unapproved reload: err = %v", err)
	}
	if len(h.gw.pluginList()) != 1 {
		t.Fatal("an unapproved reload changed the plugins")
	}

	// Approved, with a port change too.
	data := strings.Replace(string(h.readConfig()), `"port": 19999`, `"port": 19998`, 1)
	if err := os.WriteFile(h.cfgPath, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	h.approve()
	res, err := h.gw.ReloadPlugins(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(res.Added, ",") != "beta" || strings.Join(res.Restart, ",") != "port" || h.gw.currentConfig().Port != 19999 {
		t.Fatalf("result = %+v, port %d", res, h.gw.currentConfig().Port)
	}
}

// POST /api/plugins/reload: owner tokens only.
func TestPluginReloadEndpoint(t *testing.T) {
	h := newReloadHarness(t)
	post := func(role string) (int, string) {
		r := redrawRequest(role, "")
		r.URL.Path = pluginReloadPath
		w := httptest.NewRecorder()
		h.gw.handlePluginPost(w, r)
		return w.Code, w.Body.String()
	}
	for _, role := range []string{"", "member", "automation"} {
		if code, body := post(role); code != http.StatusForbidden {
			t.Errorf("role %q: %d %s", role, code, body)
		}
	}
	h.writeConfig(h.acme, h.beta)
	if code, body := post("owner"); code != http.StatusConflict || !strings.Contains(body, "not_approved") {
		t.Fatalf("unapproved: %d %s", code, body)
	}
	h.approve()
	if code, body := post("owner"); code != http.StatusOK || !strings.Contains(body, `"added":["beta"]`) {
		t.Fatalf("approved: %d %s", code, body)
	}
}

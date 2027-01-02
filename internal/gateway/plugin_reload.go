package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"conduit/internal/auth"
	"conduit/internal/config"
	"conduit/internal/middleware"
	"conduit/internal/plugins"
)

// Plugin reload (docs/plugins.md, "Reloading plugins"): the plugins
// section of the config file and every plugin's manifest are read again
// while the gateway runs, so a plugin added to the config, or a plugin
// program upgraded with new tools or views, is in use without a restart.
//
// The file must be the approved one (config.VerifyApproved), exactly as at
// startup: approval is what lets a plugin in, not who asks for the reload.
// Only the plugins section is taken from it. Any other section that
// differs from what the gateway runs is named in the answer as needing a
// restart, and left alone.
//
// A reload builds a new plugin set (plugins.Reload: a plugin keeping its
// name shares the write gate with the one it replaces), stops the tile
// loop and the timers, swaps the set in, registers the new plugin tools in
// place of the old (the agent's tool list, its Plugins prompt section and
// the MCP list follow), rebuilds the tile list and starts the loop and
// timers again: tiles of plugins or views no longer configured are
// removed, new ones are placed and every tile is drawn. A call already
// running on a replaced plugin finishes there; an open sheet is drawn by
// the new plugin of its name from then on.
//
// Triggers: POST /api/plugins/reload (owner tokens), which
// `conduit plugins reload` sends, and `conduit config accept` after a
// change confined to the plugins section. A plugin program that is replaced
// is taken up without either (plugin_watch.go).

const (
	pluginReloadPath = "/api/plugins/reload"
	// pluginReloadStopTimeout bounds the wait for the tile loop's draw and
	// a timer's call in flight before the swap.
	pluginReloadStopTimeout = 30 * time.Second
)

// pluginReloadState admits one reload at a time.
type pluginReloadState struct {
	mu sync.Mutex
	// own is set while the gateway itself holds mu for a replaced program:
	// somebody asking for a reload then waits instead of being refused.
	own atomic.Bool
}

// PluginReloadResult is what a reload did, as the endpoint answers it.
type PluginReloadResult struct {
	// Loaded names the enabled plugins whose manifest was read.
	Loaded []string `json:"loaded"`
	// Failed are the enabled plugins that did not load, and why.
	Failed []PluginReloadFailure `json:"failed,omitempty"`
	// Disabled names the entries marked disabled.
	Disabled []string `json:"disabled,omitempty"`
	// Added, Removed and Changed compare the entries with the ones the
	// gateway ran before, by name.
	Added   []string `json:"added,omitempty"`
	Removed []string `json:"removed,omitempty"`
	Changed []string `json:"changed,omitempty"`
	// Tools is how many plugin tools are registered now; Rejected the
	// ones refused for their names.
	Tools    int      `json:"tools"`
	Rejected []string `json:"rejected,omitempty"`
	// Restart names the other top-level config sections whose value in
	// the file differs from the running one: they apply at a restart.
	Restart []string `json:"restart,omitempty"`
}

// PluginReloadFailure is one plugin that did not load.
type PluginReloadFailure struct {
	Plugin string `json:"plugin"`
	Error  string `json:"error"`
}

var (
	errPluginReloadBusy     = errors.New("a plugin reload is already running")
	errPluginReloadDraining = errors.New("the gateway is shutting down")
)

// pluginReloadRefused is a config file the reload will not use.
type pluginReloadRefused struct{ err error }

func (e *pluginReloadRefused) Error() string { return e.err.Error() }
func (e *pluginReloadRefused) Unwrap() error { return e.err }

// ReloadPlugins reads the plugins section of the approved config file and
// every plugin's manifest again and puts them in use.
func (g *Gateway) ReloadPlugins(ctx context.Context) (*PluginReloadResult, error) {
	if g.draining() {
		return nil, errPluginReloadDraining
	}
	if !g.pluginReload.mu.TryLock() {
		if !g.pluginReload.own.Load() {
			return nil, errPluginReloadBusy
		}
		g.pluginReload.mu.Lock()
	}
	defer g.pluginReload.mu.Unlock()
	next, err := g.approvedConfigForReload(ctx)
	if err != nil {
		return nil, err
	}
	return g.reloadPluginsWith(ctx, next), nil
}

// approvedConfigForReload is the config file parsed as at startup (runtime
// settings laid over it), refused unless it is the approved one.
func (g *Gateway) approvedConfigForReload(ctx context.Context) (*config.Config, error) {
	g.reload.mu.Lock()
	path := g.reload.path
	g.reload.mu.Unlock()
	if path == "" {
		return nil, errConfigReloadUnavailable
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	dataDir := ""
	if cur := g.currentConfig(); cur != nil {
		dataDir = cur.DataDir
	}
	if _, err := config.VerifyApproved(path, approvedStateDir(dataDir)); err != nil {
		return nil, &pluginReloadRefused{err}
	}
	// The file checked must be the file used.
	again, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	if !bytes.Equal(data, again) {
		return nil, &pluginReloadRefused{errors.New("the config file changed during the reload; try again")}
	}
	if g.settingsUsable() {
		if eff, err := g.effectiveConfig(ctx, data); err == nil && eff.Config != nil {
			return eff.Config, nil
		}
	}
	next, err := config.Parse(data)
	if err != nil {
		return nil, &pluginReloadRefused{fmt.Errorf("the config file does not load: %w", err)}
	}
	return next, nil
}

// reloadPluginsWith puts next's plugins section in use. The caller holds
// pluginReload.mu.
func (g *Gateway) reloadPluginsWith(ctx context.Context, next *config.Config) *PluginReloadResult {
	cur := g.currentConfig()
	if cur == nil {
		cur = &config.Config{}
	}
	old := g.pluginList()

	lctx, cancel := context.WithTimeout(ctx, pluginLoadTimeout)
	ps := plugins.Reload(lctx, next.Plugins, pluginDataRoot(cur.DataDir, next.Plugins, g.logger), g.logger, old)
	cancel()
	return g.swapPlugins(cur, next, ps)
}

// swapPlugins puts ps, loaded from next's plugins section, in use. The
// caller holds pluginReload.mu.
func (g *Gateway) swapPlugins(cur, next *config.Config, ps []*plugins.Plugin) *PluginReloadResult {
	// Stop what runs on the old set, swap, start again on the new one.
	tilesRunning, timersRunning := g.pluginTilesRunning(), g.pluginTimersRunning()
	sctx, scancel := context.WithTimeout(context.Background(), pluginReloadStopTimeout)
	g.stopPluginTimers(sctx)
	g.stopPluginTiles(sctx)
	scancel()

	g.pluginsMu.Lock()
	g.plugins = ps
	g.pluginsMu.Unlock()
	g.memberPlugins.noteChange()

	res := &PluginReloadResult{Loaded: []string{}}
	if g.tools != nil {
		g.tools.SetPluginTools(allPluginTools(ps))
		res.Tools = len(g.tools.PluginToolNames())
		res.Rejected = g.tools.PluginToolRejections()
		if g.agentSystem != nil {
			g.agentSystem.SetTools(convertToolsToAIFormat(g.tools))
			g.agentSystem.SetPluginGuide(pluginGuide(ps, g.tools))
		}
		if g.mcpServer != nil {
			g.mcpServer.RegisterTools()
		}
	}

	// A member who lost a plugin loses what runs for them now; the rest
	// load again from the new entries at their next use.
	g.memberPlugins.sweep()

	g.rebuildPluginTiles()
	if tilesRunning {
		g.startPluginTiles(g.lifecycleCtx())
	}
	if timersRunning {
		g.startPluginTimers(g.lifecycleCtx())
	}

	// The running config now holds the plugins section in use.
	g.reload.mu.Lock()
	c := *cur
	if now := g.currentConfig(); now != nil {
		c = *now
	}
	c.Plugins = next.Plugins
	g.reload.live.Store(&c)
	g.reload.mu.Unlock()

	for _, p := range ps {
		switch {
		case p.Entry.Disabled:
			res.Disabled = append(res.Disabled, p.Name())
		case p.Loaded():
			res.Loaded = append(res.Loaded, p.Name())
		default:
			why := "not loaded"
			if p.Err != nil {
				why = p.Err.Error()
			}
			res.Failed = append(res.Failed, PluginReloadFailure{Plugin: p.Name(), Error: why})
		}
	}
	res.Added, res.Removed, res.Changed = diffPluginEntries(cur.Plugins, next.Plugins)
	res.Restart = restartSections(cur, next)
	g.logger.Info("plugins reloaded", "component", "plugins",
		"loaded", len(res.Loaded), "failed", len(res.Failed), "tools", res.Tools,
		"added", res.Added, "removed", res.Removed, "changed", res.Changed, "restart", res.Restart)
	return res
}

func (g *Gateway) pluginTilesRunning() bool {
	ts := &g.pluginTiles
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.cancel != nil
}

func (g *Gateway) pluginTimersRunning() bool {
	ts := &g.pluginTimers
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.cancel != nil
}

// diffPluginEntries compares two plugins sections entry by entry.
func diffPluginEntries(old, next config.PluginsConfig) (added, removed, changed []string) {
	was := map[string]config.PluginEntry{}
	for _, e := range old.Entries {
		was[e.Name] = e
	}
	is := map[string]bool{}
	for _, e := range next.Entries {
		is[e.Name] = true
		o, ok := was[e.Name]
		switch {
		case !ok:
			added = append(added, e.Name)
		case !reflect.DeepEqual(o, e):
			changed = append(changed, e.Name)
		}
	}
	for _, e := range old.Entries {
		if !is[e.Name] {
			removed = append(removed, e.Name)
		}
	}
	return added, removed, changed
}

// restartSections names the top-level config sections other than plugins
// whose value differs between cur and next (compared as JSON, which is
// what the file holds; secrets redact the same on both sides).
func restartSections(cur, next *config.Config) []string {
	a, b := reflect.ValueOf(cur).Elem(), reflect.ValueOf(next).Elem()
	t := a.Type()
	var out []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name := strings.Split(f.Tag.Get("json"), ",")[0]
		if name == "-" || name == "plugins" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		x, err1 := json.Marshal(a.Field(i).Interface())
		y, err2 := json.Marshal(b.Field(i).Interface())
		if err1 != nil || err2 != nil || !bytes.Equal(x, y) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// handlePluginReload serves POST /api/plugins/reload (owner tokens; no
// body). The answer is a PluginReloadResult with 200, or {"error", "code"}
// with 403 not_allowed, 409 busy, 409 not_approved (the config file is not
// the approved one, or does not load), 503 draining or unavailable (no
// config file known). The control socket (control_socket.go) asks the
// same without a token.
func (g *Gateway) handlePluginReload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	info := middleware.GetAuthInfo(r.Context())
	owner := info != nil
	if owner {
		role, _ := auth.TokenRole(info.Metadata)
		owner = auth.RolePrincipal(role).IsOwner()
	}
	if !owner {
		writeJSON(w, http.StatusForbidden, pluginReloadRefusal{Error: "this endpoint requires an owner-role token", Code: ingestCodeNotAllowed})
		return
	}
	// The reload outlives a caller that hangs up: once begun it finishes.
	status, body := g.answerPluginReload(context.WithoutCancel(r.Context()), "token "+info.ClientName)
	writeJSON(w, status, body)
}

// pluginReloadRefusal is the answer to a refused or failed reload.
type pluginReloadRefusal struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

// answerPluginReload runs one reload and gives the HTTP status and body
// both callers answer with; by says who asked, for the log.
func (g *Gateway) answerPluginReload(ctx context.Context, by string) (int, any) {
	start := time.Now()
	res, err := g.ReloadPlugins(ctx)
	var refused *pluginReloadRefused
	switch {
	case err == nil:
	case errors.Is(err, errPluginReloadDraining):
		return http.StatusServiceUnavailable, pluginReloadRefusal{err.Error(), ingestCodeDraining}
	case errors.Is(err, errPluginReloadBusy):
		return http.StatusConflict, pluginReloadRefusal{err.Error(), "busy"}
	case errors.Is(err, errConfigReloadUnavailable):
		return http.StatusServiceUnavailable, pluginReloadRefusal{"the gateway does not know its config file", "unavailable"}
	case errors.As(err, &refused):
		return http.StatusConflict, pluginReloadRefusal{err.Error(), "not_approved"}
	default:
		g.logger.Warn("plugin reload failed", "component", "plugins", "error", err)
		return http.StatusInternalServerError, pluginReloadRefusal{err.Error(), "failed"}
	}
	g.logger.Info("plugin reload asked for", "component", "plugins", "by", by,
		"duration_ms", time.Since(start).Milliseconds())
	return http.StatusOK, res
}

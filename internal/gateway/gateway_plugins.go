package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"conduit/internal/agent"
	"conduit/internal/config"
	"conduit/internal/datadir"
	"conduit/internal/hoststat"
	"conduit/internal/plugins"
	"conduit/internal/sandbox"
	"conduit/internal/tools"
	"conduit/internal/tools/types"
)

// pluginLoadTimeout bounds reading every plugin's manifest at start
// (they run in parallel, each bounded by plugins.ManifestTimeout).
const pluginLoadTimeout = 2 * plugins.ManifestTimeout

// loadPlugins reads the configured plugins' manifests and hands their
// tools to the registry, which registers them with SetServices. A plugin
// that fails to load is logged and kept, so status and the CLI can say
// why; the gateway starts regardless.
func loadPlugins(cfg *config.Config, reg *tools.Registry, logger *slog.Logger) []*plugins.Plugin {
	if len(cfg.Plugins.Entries) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), pluginLoadTimeout)
	defer cancel()
	ps := plugins.Load(ctx, cfg.Plugins, pluginDataRoot(cfg.DataDir, cfg.Plugins, logger), logger)
	reg.SetPluginTools(allPluginTools(ps))
	return ps
}

// allPluginTools is every plugin's tools, SeriesJoin when a plugin offers
// series, and Plugin when an entry has on_demand.
func allPluginTools(ps []*plugins.Plugin) []types.Tool {
	var ts []types.Tool
	for _, p := range ps {
		ts = append(ts, p.Tools()...)
	}
	if join, ok := plugins.NewSeriesJoin(ps); ok {
		ts = append(ts, join)
	}
	if od, ok := plugins.NewOnDemand(ps); ok {
		ts = append(ts, od)
	}
	return ts
}

// pluginDataRoot is the data directory plugins with private_data keep
// their directory under, "" when it is not known. Such a directory is off
// limits to the agent's file tools and, best effort, to Bash, like
// members' files (sandbox.DenyTree); this records the path when an entry
// sets private_data.
func pluginDataRoot(dataDir string, pc config.PluginsConfig, logger *slog.Logger) string {
	dd, err := datadir.New(dataDir)
	if err != nil {
		logger.Warn("plugins: no data dir; plugins with private_data will not load", "component", "plugins", "error", err)
		return ""
	}
	for _, e := range pc.Entries {
		if e.PrivateData {
			sandbox.DenyTree(plugins.PrivateDataRoot(dd.Root()))
			break
		}
	}
	return dd.Root()
}

// pluginList is the plugin set the gateway runs now. A reload
// (plugin_reload.go) replaces the whole slice and never changes one in
// place, so a caller may keep what it got.
func (g *Gateway) pluginList() []*plugins.Plugin {
	g.pluginsMu.RLock()
	defer g.pluginsMu.RUnlock()
	return g.plugins
}

// pluginGuide is the Plugins prompt section body: the guides of plugins
// with at least one registered tool.
func pluginGuide(ps []*plugins.Plugin, reg *tools.Registry) string {
	registered := map[string]bool{}
	for _, n := range reg.PluginToolNames() {
		registered[n] = true
	}
	var withTools []*plugins.Plugin
	for _, p := range ps {
		for _, t := range p.Tools() {
			if registered[t.Name()] {
				withTools = append(withTools, p)
				break
			}
		}
	}
	guides := plugins.Guides(withTools)
	if registered[plugins.SeriesJoinName] {
		guides = plugins.SeriesGuide(ps) + "\n\n" + guides
	}
	return guides
}

// pluginsCheck is the `plugins` check of GET /api/status: warn when a
// configured, enabled plugin did not load or a plugin tool was refused
// for its name. Names and counts only; reasons are in the log.
func (g *Gateway) pluginsCheck() (hoststat.Check, bool) {
	ps := g.pluginList()
	if len(ps) == 0 {
		return hoststat.Check{}, false
	}
	loaded, enabled := 0, 0
	var failed []string
	for _, p := range ps {
		if p.Entry.Disabled {
			continue
		}
		enabled++
		if p.Loaded() {
			loaded++
		} else {
			failed = append(failed, p.Name())
		}
	}
	c := hoststat.Check{Name: "plugins", State: hoststat.OK,
		Detail: fmt.Sprintf("%d of %d loaded", loaded, enabled)}
	if g.tools != nil {
		if n := len([]rune(pluginGuide(ps, g.tools))); n > agent.PluginGuideMaxChars {
			c.State = hoststat.Warn
			c.Detail += fmt.Sprintf("; the plugins' guides have %d characters and the prompt takes %d: the last ones are cut", n, agent.PluginGuideMaxChars)
		}
	}
	if len(failed) > 0 {
		c.State = hoststat.Warn
		c.Detail += "; not loaded: " + strings.Join(failed, ", ")
	}
	if bad := g.pluginWatchProblems(); len(bad) > 0 {
		c.State = hoststat.Warn
		c.Detail += "; replaced program does not load, tools as before: " + strings.Join(bad, ", ")
	}
	if bad := g.pluginTileProblems(); len(bad) > 0 {
		c.State = hoststat.Warn
		c.Detail += "; tiles showing an error: " + strings.Join(bad, ", ")
	}
	if bad := g.pluginTimerProblems(); len(bad) > 0 {
		c.State = hoststat.Warn
		c.Detail += "; timer failing: " + strings.Join(bad, ", ")
	}
	if n := g.memberPlugins.problems(); n > 0 {
		c.State = hoststat.Warn
		c.Detail += fmt.Sprintf("; %d members' copies failing", n)
	}
	if g.tools != nil {
		if n := len(g.tools.PluginToolRejections()); n > 0 {
			c.State = hoststat.Warn
			c.Detail += fmt.Sprintf("; %d tools refused for their names", n)
		}
	}
	return c, true
}

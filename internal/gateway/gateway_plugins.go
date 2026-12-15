package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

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
	// Plugins with private_data keep a directory under the data directory.
	// It is off limits to the agent's file tools and, best effort, to Bash,
	// like members' files (sandbox.DenyTree). This only records the path.
	dataRoot := ""
	if dd, err := datadir.New(cfg.DataDir); err != nil {
		logger.Warn("plugins: no data dir; plugins with private_data will not load", "component", "plugins", "error", err)
	} else {
		dataRoot = dd.Root()
		for _, e := range cfg.Plugins.Entries {
			if e.PrivateData {
				sandbox.DenyTree(plugins.PrivateDataRoot(dataRoot))
				break
			}
		}
	}
	ps := plugins.Load(ctx, cfg.Plugins, dataRoot, logger)
	var ts []types.Tool
	for _, p := range ps {
		ts = append(ts, p.Tools()...)
	}
	reg.SetPluginTools(ts)
	return ps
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
	return plugins.Guides(withTools)
}

// pluginsCheck is the `plugins` check of GET /api/status: warn when a
// configured, enabled plugin did not load or a plugin tool was refused
// for its name. Names and counts only; reasons are in the log.
func (g *Gateway) pluginsCheck() (hoststat.Check, bool) {
	if len(g.plugins) == 0 {
		return hoststat.Check{}, false
	}
	loaded, enabled := 0, 0
	var failed []string
	for _, p := range g.plugins {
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
	if len(failed) > 0 {
		c.State = hoststat.Warn
		c.Detail += "; not loaded: " + strings.Join(failed, ", ")
	}
	if bad := g.pluginTileProblems(); len(bad) > 0 {
		c.State = hoststat.Warn
		c.Detail += "; tiles showing an error: " + strings.Join(bad, ", ")
	}
	if bad := g.pluginTimerProblems(); len(bad) > 0 {
		c.State = hoststat.Warn
		c.Detail += "; timer failing: " + strings.Join(bad, ", ")
	}
	if g.tools != nil {
		if n := len(g.tools.PluginToolRejections()); n > 0 {
			c.State = hoststat.Warn
			c.Detail += fmt.Sprintf("; %d tools refused for their names", n)
		}
	}
	return c, true
}

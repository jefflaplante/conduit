package gateway

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/config"
	"conduit/internal/hoststat"
	"conduit/internal/tools"
	"conduit/internal/tools/types"
)

// A plugin small enough to be a shell script: a manifest with one read tool.
const scriptPlugin = `#!/bin/sh
[ "$2" = manifest ] || exit 2
cat <<'JSON'
{"protocol":1,"name":"acme","version":"0.1","description":"Acme lists.","guide":"Use acme_list.",
 "tools":[{"name":"list","description":"List.","input_schema":{"type":"object"},"effect":"read"}]}
JSON
`

func TestLoadPluginsWiring(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "acme")
	if err := os.WriteFile(path, []byte(scriptPlugin), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Plugins: config.PluginsConfig{Entries: []config.PluginEntry{
		{Name: "acme", Path: path},
		{Name: "gone", Path: filepath.Join(dir, "missing")},
	}}}
	reg := tools.NewRegistry(config.ToolsConfig{Sandbox: config.SandboxConfig{WorkspaceDir: dir}})
	ps := loadPlugins(cfg, reg, nil)
	reg.SetServices(&types.ToolServices{})

	if !reg.IsToolEnabled("acme_list") {
		t.Fatal("acme_list not registered")
	}
	if g := pluginGuide(ps, reg); !strings.HasPrefix(g, "### acme (tools acme_*)") || !strings.Contains(g, "Use acme_list.") {
		t.Errorf("guide = %q", g)
	}
	g := &Gateway{plugins: ps, tools: reg}
	c, ok := g.pluginsCheck()
	if !ok || c.State != hoststat.Warn || !strings.Contains(c.Detail, "1 of 2 loaded; not loaded: gone") {
		t.Errorf("check = %+v", c)
	}
	if _, ok := (&Gateway{}).pluginsCheck(); ok {
		t.Error("check without plugins")
	}
}

// A plugin that shares a series tool brings SeriesJoin and its line in the
// prompt; one that does not brings neither.
func TestSeriesJoinWiring(t *testing.T) {
	for name, tool := range map[string]string{"with": "series", "without": "list"} {
		dir := t.TempDir()
		path := filepath.Join(dir, "acme")
		script := strings.Replace(scriptPlugin, `"name":"list"`, `"share":true,"name":"`+tool+`"`, 1)
		if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		cfg := &config.Config{Plugins: config.PluginsConfig{Entries: []config.PluginEntry{{Name: "acme", Path: path}}}}
		reg := tools.NewRegistry(config.ToolsConfig{Sandbox: config.SandboxConfig{WorkspaceDir: dir}})
		ps := loadPlugins(cfg, reg, nil)
		reg.SetServices(&types.ToolServices{})
		want := name == "with"
		if got := reg.IsToolEnabled("SeriesJoin"); got != want {
			t.Errorf("%s series: SeriesJoin enabled = %v", name, got)
		}
		if got := strings.Contains(pluginGuide(ps, reg), "use SeriesJoin"); got != want {
			t.Errorf("%s series: the guide's line = %v", name, got)
		}
	}
}

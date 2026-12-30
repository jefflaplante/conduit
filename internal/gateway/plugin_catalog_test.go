package gateway

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/ai"
	"conduit/internal/config"
	"conduit/internal/tools"
	"conduit/internal/tools/types"
)

const catalogPlugin = `#!/bin/sh
cat <<'JSON'
{"protocol":1,"name":"acme","version":"1","description":"Acme lists.","guide":"Use acme_add.","tools":[
 {"name":"add","description":"Add.","input_schema":{"type":"object","additionalProperties":false,"properties":{"text":{"type":"string"}}},"effect":"write"},
 {"name":"wipe","description":"Wipe.","input_schema":{"type":"object"},"effect":"write","origins":["tap","cli"]},
 {"name":"tick","description":"Timer.","input_schema":{"type":"object"},"effect":"write","origins":["timer","cli"]}]}
JSON
`

func pluginCatalog(t *testing.T, entry config.PluginEntry) (*tools.Registry, map[string]ai.Tool, string) {
	t.Helper()
	dir := t.TempDir()
	entry.Name, entry.Path = "acme", filepath.Join(dir, "acme")
	if err := os.WriteFile(entry.Path, []byte(catalogPlugin), 0o700); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry(config.ToolsConfig{Sandbox: config.SandboxConfig{WorkspaceDir: dir}})
	ps := loadPlugins(&config.Config{Plugins: config.PluginsConfig{Entries: []config.PluginEntry{entry}}}, reg, nil)
	reg.SetServices(&types.ToolServices{})
	byName := map[string]ai.Tool{}
	for _, tool := range convertToolsToAIFormat(reg) {
		byName[tool.Name] = tool
	}
	return reg, byName, pluginGuide(ps, reg)
}

// The model is sent the plugin tools it can use, once each, and nothing
// about the ones only a timer or a device calls. All stay registered.
func TestPluginToolsSentToTheModel(t *testing.T) {
	reg, sent, guide := pluginCatalog(t, config.PluginEntry{})
	if sent["acme_add"].Name == "" || sent["acme_wipe"].Name == "" || sent["acme_tick"].Name != "" || sent["Plugin"].Name != "" {
		t.Fatalf("sent: %v", sent)
	}
	if sent["acme_add"].Description != "Add." || sent["acme_add"].Parameters["additionalProperties"] != nil {
		t.Errorf("acme_add = %+v", sent["acme_add"])
	}
	if !reg.IsToolEnabled("acme_tick") || !strings.HasPrefix(guide, "### acme (tools acme_*)\n") {
		t.Errorf("guide %q", guide)
	}

	reg, sent, guide = pluginCatalog(t, config.PluginEntry{OnDemand: true})
	if sent["acme_add"].Name != "" || sent["acme_wipe"].Name != "" || !strings.Contains(sent["Plugin"].Description, "acme_add, acme_wipe") ||
		strings.Contains(sent["Plugin"].Description, "tick") {
		t.Fatalf("sent on demand: %v", sent)
	}
	if !reg.IsToolEnabled("acme_add") || !strings.HasPrefix(guide, "### acme (tools acme_*, through Plugin)\n") {
		t.Errorf("guide %q", guide)
	}
}

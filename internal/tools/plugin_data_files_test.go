package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/principal"
	"conduit/internal/sandbox"
)

// <data_dir>/plugin-data (the private directories of plugins whose entry
// sets private_data) is off limits to the owner's file tools in code,
// whatever allowed_paths says, and to Bash as a best-effort tripwire.
func pluginDataFixture(t *testing.T) (*Registry, string, string) {
	t.Helper()
	registry, tempDir := setupTestRegistry(t, "workspace", "sandbox")
	dataDir := filepath.Join(tempDir, "data") // inside allowed_paths
	store := filepath.Join(dataDir, "plugin-data", "acme", "readings.txt")
	if err := os.MkdirAll(filepath.Dir(store), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store, []byte("CANARY-PLUGIN-ACME"), 0o600); err != nil {
		t.Fatal(err)
	}
	sandbox.DenyTree(filepath.Join(dataDir, "plugin-data"))
	t.Cleanup(sandbox.ResetDenied)
	return registry, dataDir, store
}

func TestFileToolsRefusePluginData(t *testing.T) {
	registry, dataDir, store := pluginDataFixture(t)
	ctx := principal.With(context.Background(), principal.Owner)
	// Errors may echo the path the caller gave; content must never come
	// back, and listings must never name the plugin's files.
	leaked := func(v interface{}) bool {
		raw, _ := json.Marshal(v)
		return strings.Contains(string(raw), "CANARY-PLUGIN")
	}
	listed := func(v interface{}) bool {
		raw, _ := json.Marshal(v)
		return leaked(v) || strings.Contains(string(raw), "readings.txt")
	}
	read := &ReadFileTool{registry: registry}
	write := &WriteFileTool{registry: registry}
	list := &ListFilesTool{registry: registry}
	rel := filepath.Join("..", "data", "plugin-data", "acme", "readings.txt")
	for _, p := range []string{store, rel} {
		if res, _ := read.Execute(ctx, map[string]interface{}{"path": p}); res.Success || leaked(res) {
			t.Errorf("Read %s: %+v", p, res)
		}
		if res, _ := write.Execute(ctx, map[string]interface{}{"path": p, "content": "pwned"}); res.Success {
			t.Errorf("Write %s succeeded", p)
		}
	}
	if res, _ := list.Execute(ctx, map[string]interface{}{"path": filepath.Join(dataDir, "plugin-data")}); res.Success || listed(res) {
		t.Errorf("Glob of plugin-data: %+v", res)
	}
	if res, _ := list.Execute(ctx, map[string]interface{}{"path": dataDir, "pattern": "**/*.txt"}); listed(res) {
		t.Errorf("glob of the data dir: %+v", res)
	}
	if b, _ := os.ReadFile(store); string(b) != "CANARY-PLUGIN-ACME" {
		t.Fatalf("the plugin's file changed: %q", b)
	}
	if err := sandbox.CheckWrite(store); err == nil {
		t.Fatal("CheckWrite accepts a plugin's private file")
	}
}

func TestBashRefusesPluginData(t *testing.T) {
	registry, dataDir, store := pluginDataFixture(t)
	pluginData := filepath.Join(dataDir, "plugin-data")
	for _, c := range []struct{ cmd, cwd string }{
		{"cat " + store, ""},
		{"sqlite3 '" + pluginData + "'/acme/acme.db .dump", ""},
		{"ls data/plugin-data", filepath.Dir(dataDir)},
		{"tar czf /tmp/x.tgz plugin-data", dataDir},
		{"cat readings.txt", filepath.Join(pluginData, "acme")},
	} {
		cwd := c.cwd
		if cwd == "" {
			cwd = registry.sandboxCfg.WorkspaceDir
		}
		why := protectedPathDenial(c.cmd, cwd)
		if why == "" {
			t.Errorf("Bash allowed %q in %s", c.cmd, cwd)
		} else if !strings.Contains(why, "plugin") {
			t.Errorf("%q refused for the wrong reason: %s", c.cmd, why)
		}
	}
	for _, ok := range []string{"ls", "cat README.md", "echo plugin data"} {
		if why := protectedPathDenial(ok, registry.sandboxCfg.WorkspaceDir); why != "" {
			t.Errorf("Bash refused %q: %s", ok, why)
		}
	}
}

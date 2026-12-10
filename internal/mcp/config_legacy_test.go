package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// A conduit entry left at the old default port (18790, now the HTTPS
// listener's) is restored by Cleanup pointing at this server's port, with
// the rest of the file kept.
func TestCleanupMovesLegacyConduitURLToCurrentPort(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".mcp.json")
	stale := `{"mcpServers":{"conduit":{"type":"http","url":"http://127.0.0.1:18790/mcp","headers":{"Authorization":"Bearer x"}},"other":{"command":"tool","args":["a"]}},"extra":1}`
	if err := os.WriteFile(path, []byte(stale), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := NewMCPConfigManager(dir, 18791)
	if err := mgr.Setup(); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Cleanup(); err != nil {
		t.Fatal(err)
	}

	var got struct {
		MCPServers map[string]map[string]any `json:"mcpServers"`
		Extra      int                       `json:"extra"`
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("restored file does not parse: %v\n%s", err, data)
	}
	c := got.MCPServers["conduit"]
	if c["url"] != "http://127.0.0.1:18791/mcp" {
		t.Errorf("conduit url = %v, want the current port", c["url"])
	}
	if h, _ := c["headers"].(map[string]any); h["Authorization"] != "Bearer x" {
		t.Errorf("conduit headers lost: %v", c["headers"])
	}
	if got.MCPServers["other"]["command"] != "tool" || got.Extra != 1 {
		t.Errorf("other content lost: %s", data)
	}
}

// Anything but the exact legacy entry is restored byte for byte.
func TestCleanupKeepsNonLegacyContentUnchanged(t *testing.T) {
	cases := map[string]string{
		"explicit other port": `{"mcpServers":{"conduit":{"type":"http","url":"http://127.0.0.1:19999/mcp"}}}`,
		"no conduit entry":    `{"mcpServers":{"other":{"type":"http","url":"http://127.0.0.1:18790/mcp"}}}`,
		"no servers":          `{"x": true}`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, ".mcp.json")
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			mgr := NewMCPConfigManager(dir, 18791)
			if err := mgr.Setup(); err != nil {
				t.Fatal(err)
			}
			if err := mgr.Cleanup(); err != nil {
				t.Fatal(err)
			}
			data, _ := os.ReadFile(path)
			if string(data) != content {
				t.Errorf("restored %q, want %q", data, content)
			}
		})
	}
}

// A server explicitly configured on 18790 keeps the entry as it is.
func TestRefreshLegacyURLLeavesPort18790Alone(t *testing.T) {
	in := []byte(`{"mcpServers":{"conduit":{"type":"http","url":"http://127.0.0.1:18790/mcp"}}}`)
	if out := refreshLegacyURL(in, 18790); string(out) != string(in) {
		t.Errorf("changed: %s", out)
	}
}

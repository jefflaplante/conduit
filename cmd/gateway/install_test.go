package main

import (
	"path/filepath"
	"testing"

	"conduit/internal/config"
)

func TestConfigPathValues(t *testing.T) {
	cfg := &config.Config{}
	cfg.SecretsFile = "secrets.env"
	cfg.Database.Path = "/var/lib/conduit/gateway.db"
	cfg.Workspace.ContextDir = "./workspace"
	cfg.Tools.Sandbox.AllowedPaths = []string{"./workspace", "/tmp"}
	cfg.MCP.TokenFile = "${MCP_TOKEN_FILE}"
	cfg.Port = 19999

	got := map[string][]string{}
	for _, v := range configPathValues(cfg, "/etc/acme/config.json") {
		got[v.Key] = append(got[v.Key], v.Path)
	}
	want := map[string][]string{
		"secrets_file":                {"/etc/acme/secrets.env"},
		"database.path":               {"/var/lib/conduit/gateway.db"},
		"tools.sandbox.allowed_paths": {"/etc/acme/workspace", "/tmp"},
		"tools.sandbox.workspace_dir": nil,
	}
	for key, paths := range want {
		if len(got[key]) != len(paths) {
			t.Errorf("%s: got %v, want %v", key, got[key], paths)
			continue
		}
		for i, p := range paths {
			if got[key][i] != filepath.Clean(p) {
				t.Errorf("%s[%d]: got %q, want %q", key, i, got[key][i], p)
			}
		}
	}
	if _, ok := got["mcp.token_file"]; ok {
		t.Errorf("an unexpanded ${VAR} value must be skipped: %v", got["mcp.token_file"])
	}
	// context_dir does not look like a path key by name: the workspace is a
	// root the caller resolves itself, so nothing is lost.
	for key := range got {
		if key == "port" {
			t.Errorf("non-path key listed: %s", key)
		}
	}
}

func TestTooBroad(t *testing.T) {
	for _, p := range []string{"/", "/home/u", "/etc", "/opt"} {
		if !tooBroad(p, "/home/u") {
			t.Errorf("%s should be refused as a root", p)
		}
	}
	// The roots reach tooBroad resolved: on macOS /etc is /private/etc.
	for _, d := range []string{"/etc", "/tmp", "/var"} {
		if real, err := filepath.EvalSymlinks(d); err == nil && !tooBroad(real, "/home/u") {
			t.Errorf("%s (%s resolved) should be refused as a root", real, d)
		}
	}
	for _, p := range []string{"/home/u/ocgo", "/etc/conduit", "/opt/conduit"} {
		if tooBroad(p, "/home/u") {
			t.Errorf("%s should be allowed as a root", p)
		}
	}
}

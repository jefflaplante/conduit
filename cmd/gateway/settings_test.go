package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/config"
	"conduit/internal/sessions"
	"conduit/internal/settings"
)

const settingsTestConfig = `{
  "port": 19999,
  "data_dir": "DATADIR",
  "database": {"path": "DATADIR/gateway.db"},
  "auth": {"token_secret": "synthetic-settings-test-secret"},
  "ai": {
    "default_provider": "alpha",
    "providers": [
      {"name": "alpha", "type": "openai", "api_key": "${SETTINGS_CLI_TEST_KEY}", "base_url": "http://127.0.0.1:1", "model": "model-a", "timeout_seconds": 300}
    ]
  },
  "tools": {"enabled_tools": ["Read"], "max_tool_chains": 25, "sandbox": {"allowed_paths": ["/tmp"]}}
}`

func newSettingsCLIEnv(t *testing.T) (string, *config.Config) {
	t.Helper()
	t.Setenv("SETTINGS_CLI_TEST_KEY", "synthetic-key")
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(strings.ReplaceAll(settingsTestConfig, "DATADIR", dir)), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := sessions.NewStore(filepath.Join(dir, "gateway.db")) // as the gateway creates it
	if err != nil {
		t.Fatal(err)
	}
	store.Close()
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, cfg
}

func TestSettingsCLISetListAndStartupOverlay(t *testing.T) {
	path, cfg := newSettingsCLIEnv(t)
	ctx := context.Background()
	env, err := openSettings(path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer env.close()

	// By index: stored under the provider's name.
	_, key, err := applySetting(ctx, env, settings.Change{Path: []string{"ai", "providers", "0", "timeout_seconds"}, Value: 45.0})
	if err != nil || key != "ai.providers.alpha.timeout_seconds" {
		t.Fatalf("set: %q %v", key, err)
	}
	if _, _, err := applySetting(ctx, env, settings.Change{Path: []string{"tool_policy", "classes", "message.group"}, Value: "deny"}); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]settings.Change{
		"file-only key":   {Path: []string{"port"}, Value: 1.0},
		"invalid value":   {Path: []string{"tool_policy", "default"}, Value: "sometimes"},
		"literal secret":  {Path: []string{"ai", "providers", "alpha", "api_key"}, Value: "sk-literal"},
		"unknown element": {Path: []string{"ai", "providers", "nobody", "model"}, Value: "m"},
	} {
		if _, _, err := applySetting(ctx, env, c); err == nil {
			t.Errorf("%s was stored", name)
		}
	}
	var out bytes.Buffer
	if err := listSettings(ctx, &out, env, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "overrides config.json") || !strings.Contains(out.String(), `tool_policy.classes."message.group"`) {
		t.Errorf("list:\n%s", out.String())
	}

	eff := overlayRuntimeSettings(path, cfg, "")
	if eff.AI.Providers[0].TimeoutSeconds != 45 || eff.ToolPolicy.Classes["message.group"] != "deny" {
		t.Errorf("startup overlay not applied: %d %v", eff.AI.Providers[0].TimeoutSeconds, eff.ToolPolicy.Classes)
	}
	if cfg.AI.Providers[0].TimeoutSeconds != 300 {
		t.Error("the loaded config was changed in place")
	}
	if lock := settingsFileLock(path); lock == nil || lock([]string{"ai", "providers", "alpha", "timeout_seconds"}) == "" ||
		lock([]string{"tool_policy", "classes"}) == "" || lock([]string{"port"}) != "" {
		t.Error("file editor lock is wrong")
	}

	if _, _, err := applySetting(ctx, env, settings.Change{Path: []string{"ai", "providers", "alpha", "timeout_seconds"}, Unset: true}); err != nil {
		t.Fatal(err)
	}
	if eff := overlayRuntimeSettings(path, cfg, ""); eff.AI.Providers[0].TimeoutSeconds != 300 {
		t.Errorf("after unset: %d", eff.AI.Providers[0].TimeoutSeconds)
	}
}

func TestSettingsWriteRefusedFromAgentShell(t *testing.T) {
	t.Setenv(config.ToolShellEnv, "1")
	cmd := settingsSetCmd()
	cmd.SetArgs([]string{"tool_policy.default", "allow"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "agent's shell") {
		t.Fatalf("err = %v", err)
	}
}

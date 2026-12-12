package gateway

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/auth"
	"conduit/internal/policy"
	"conduit/internal/protocol"
	"conduit/internal/sessions"
	"conduit/internal/settings"
	toolstypes "conduit/internal/tools/types"
)

// newSettingsFixture is the reload fixture with a gateway.db, a token
// secret and a tool policy engine: runtime settings are usable.
func newSettingsFixture(t *testing.T) *reloadFixture {
	t.Helper()
	f := newReloadFixture(t)
	store, err := sessions.NewStore(filepath.Join(filepath.Dir(f.path), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	f.gw.sessions = store
	f.gw.auth = &AuthService{AuthStorage: auth.NewTokenStorage(store.DB(), "synthetic-test-secret")}
	cfg := f.gw.currentConfig()
	f.gw.policyEng = policy.New(cfg.ToolPolicy.Resolve(cfg.AgentHeartbeat.AlertTargets), nil)
	if !f.gw.settingsUsable() {
		t.Fatal("settings not usable in the fixture")
	}
	return f
}

func stores(res *toolstypes.ConfigUpdateResult) map[string]string {
	out := map[string]string{}
	for _, c := range res.Changes {
		out[c.Path] = c.Store + "/" + c.Mode
	}
	return out
}

func TestRuntimeKeysGoToTheDatabase(t *testing.T) {
	f := newSettingsFixture(t)
	ctx := context.Background()
	patch := map[string]interface{}{
		"ai":    map[string]interface{}{"providers": map[string]interface{}{"z-ai": map[string]interface{}{"timeout_seconds": 120.0}}},
		"tools": map[string]interface{}{"max_tool_chains": 30.0},
	}
	res, err := f.gw.ApplyConfigUpdate(ctx, patch)
	if err != nil {
		t.Fatal(err)
	}
	got := stores(res)
	if got["ai.providers.z-ai.timeout_seconds"] != "database/live" || got["tools.max_tool_chains"] != "file/requires_restart" {
		t.Fatalf("stores = %v", got)
	}
	file := f.file(t)
	if strings.Contains(file, "120") || !strings.Contains(file, `"max_tool_chains": 30`) {
		t.Errorf("file holds the runtime key or lost the file key:\n%s", file)
	}
	if n := f.gw.currentConfig().AI.Providers[0].TimeoutSeconds; n != 120 {
		t.Errorf("live timeout = %d", n)
	}
	rows, _ := f.gw.settingsStore().List(ctx)
	if len(rows) != 1 || rows[0].By != "agent" || !rows[0].Valid {
		t.Fatalf("rows = %+v", rows)
	}
	// What the agent reads back is the effective document.
	shown, err := f.gw.RedactedConfigFile(ctx)
	if err != nil || !strings.Contains(shown, `"timeout_seconds": 120`) {
		t.Errorf("effective file does not show the setting: %v", err)
	}
	// Setting the same value again changes nothing.
	res, err = f.gw.ApplyConfigUpdate(ctx, map[string]interface{}{
		"ai": map[string]interface{}{"providers": map[string]interface{}{"z-ai": map[string]interface{}{"timeout_seconds": 120.0}}},
	})
	if err != nil || len(res.Changes) != 0 || len(res.Unchanged) != 1 {
		t.Errorf("repeat: %+v %v", res, err)
	}
}

func TestRuntimeOnlyUpdateLeavesAReadOnlyFileAlone(t *testing.T) {
	f := newSettingsFixture(t)
	if err := os.Chmod(filepath.Dir(f.path), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(f.path), 0o700) })
	// gateway.db lives in the same directory in this fixture and is open
	// already, so it stays writable; the config file cannot be replaced.
	res, err := f.gw.ApplyConfigUpdate(context.Background(), map[string]interface{}{
		"ai": map[string]interface{}{"subagent_default_model": "glm-5.3"},
	})
	if err != nil {
		t.Skipf("database not writable in a read-only directory here: %v", err)
	}
	if res.ConfigPath != "" || f.file(t) != f.orig {
		t.Error("the config file was touched")
	}
	if f.gw.currentConfig().AI.SubagentDefaultModel != "glm-5.3" {
		t.Error("not applied live")
	}
}

func TestToolPolicyTableIsOwnerOnlyAndLive(t *testing.T) {
	f := newSettingsFixture(t)
	ctx := context.Background()
	patch := map[string]interface{}{"tool_policy": map[string]interface{}{"classes": map[string]interface{}{"message.group": "deny"}}}

	// The agent's path (no owner mark) is refused, as before.
	if _, err := f.gw.ApplyConfigUpdate(ctx, patch); err == nil {
		t.Fatal("update_config changed the tool policy")
	}
	owner := withOwnerSettings(ctx)
	// The rest of the block stays in the file, even for the owner here.
	if _, err := f.gw.ApplyConfigUpdate(owner, map[string]interface{}{"tool_policy": map[string]interface{}{"mode": "off"}}); err == nil {
		t.Fatal("tool_policy.mode changed at runtime")
	}
	res, err := f.gw.ApplyConfigUpdate(owner, patch)
	if err != nil {
		t.Fatal(err)
	}
	if got := stores(res); got["tool_policy.classes.message.group"] != "database/live" {
		t.Fatalf("stores = %v", got)
	}
	classes, _ := f.gw.policyEng.Table()
	if classes["message.group"] != policy.Deny {
		t.Errorf("engine table = %v", classes)
	}
	if f.file(t) != f.orig {
		t.Error("the config file changed")
	}
	rows, _ := f.gw.settingsStore().List(ctx)
	if len(rows) != 1 || rows[0].By != "owner" {
		t.Fatalf("rows = %+v", rows)
	}
}

func TestSettingsWatcherAppliesAnotherProcessesWrite(t *testing.T) {
	f := newSettingsFixture(t)
	ctx := context.Background()
	f.gw.reload.mu.Lock()
	f.gw.noteSettings(ctx, f.gw.settingsStore().Rev(ctx))
	f.gw.reload.mu.Unlock()

	// As `conduit settings set` does: straight to the table.
	st := f.gw.settingsStore()
	if _, err := st.Apply(ctx, []settings.Change{
		{Path: []string{"tool_policy", "classes", "message.dm"}, Value: "allow"},
		{Path: []string{"ai", "providers", "z-ai", "timeout_seconds"}, Value: 60.0},
	}, settings.Actor{By: "owner", Source: "cli"}); err != nil {
		t.Fatal(err)
	}
	live := f.gw.syncSettings(ctx)
	if len(live) != 2 {
		t.Fatalf("live keys = %v", live)
	}
	if classes, _ := f.gw.policyEng.Table(); classes["message.dm"] != policy.Allow {
		t.Errorf("table = %v", classes)
	}
	if n := f.gw.currentConfig().AI.Providers[0].TimeoutSeconds; n != 60 {
		t.Errorf("timeout = %d", n)
	}
	if again := f.gw.syncSettings(ctx); again != nil {
		t.Errorf("applied twice: %v", again)
	}
	// Unset: back to the file's value.
	if _, err := st.Apply(ctx, []settings.Change{{Path: []string{"ai", "providers", "z-ai", "timeout_seconds"}, Unset: true}}, settings.Actor{By: "owner"}); err != nil {
		t.Fatal(err)
	}
	f.gw.syncSettings(ctx)
	if n := f.gw.currentConfig().AI.Providers[0].TimeoutSeconds; n != 300 {
		t.Errorf("timeout after unset = %d", n)
	}
}

func TestConfigEditorOpensThePolicyTableAndShowsSettings(t *testing.T) {
	f := newSettingsFixture(t)
	ctx := context.Background()
	b := f.gw.ConfigEditor()
	s, err := b.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s.Locked([]string{"tool_policy", "classes"}) != "" || s.Locked([]string{"tool_policy", "mode"}) == "" {
		t.Error("lock: the class table should be open and the mode locked")
	}
	if !s.Live([]string{"tool_policy", "classes"}) {
		t.Error("the class table is not marked live")
	}
	res, err := b.Apply(ctx, map[string]interface{}{"tool_policy": map[string]interface{}{"default": "ask"}})
	if err != nil || len(res.Changes) != 1 || !res.Changes[0].InDatabase {
		t.Fatalf("apply: %+v %v", res, err)
	}
	s, _ = b.Snapshot(ctx)
	tp, _ := s.Raw["tool_policy"].(map[string]interface{})
	if tp["default"] != "ask" {
		t.Errorf("snapshot does not show the stored setting: %v", s.Raw["tool_policy"])
	}
}

func TestToolPolicySetFrame(t *testing.T) {
	f := newSettingsFixture(t)
	ctx := context.Background()
	owner := &Client{ID: "c1", Owner: true, toolPolicy: true, Send: make(chan []byte, 8)}
	other := &Client{ID: "c2", Owner: false, toolPolicy: false, Send: make(chan []byte, 8)}

	f.gw.handleToolPolicySet(ctx, other, &protocol.ToolPolicySet{RequestID: "r1", Class: "message.group", Decision: "allow"})
	if classes, _ := f.gw.policyEng.Table(); classes["message.group"] != policy.Ask {
		t.Fatalf("a non-owner connection changed the table: %v", classes)
	}
	for _, bad := range []protocol.ToolPolicySet{
		{Class: "Message Group", Decision: "allow"},
		{Class: "message.group", Decision: "sometimes"},
	} {
		bad := bad
		f.gw.handleToolPolicySet(ctx, owner, &bad)
	}
	if rows, _ := f.gw.settingsStore().List(ctx); len(rows) != 0 {
		t.Fatalf("a malformed frame was stored: %+v", rows)
	}

	f.gw.handleToolPolicySet(ctx, owner, &protocol.ToolPolicySet{RequestID: "r2", Class: "message.group", Decision: "deny"})
	if classes, _ := f.gw.policyEng.Table(); classes["message.group"] != policy.Deny {
		t.Fatalf("table = %v", classes)
	}
	frame := f.gw.toolPolicyFrame("")
	src := ""
	for _, e := range frame.Classes {
		if e.Class == "message.group" {
			src = e.Decision + "/" + e.Source
		}
	}
	if src != "deny/database" || !frame.Editable {
		t.Errorf("frame entry = %q, editable %v", src, frame.Editable)
	}
	// Removing the entry brings the built-in default back.
	f.gw.handleToolPolicySet(ctx, owner, &protocol.ToolPolicySet{Class: "message.group"})
	if classes, _ := f.gw.policyEng.Table(); classes["message.group"] != policy.Ask {
		t.Errorf("after removal: %v", classes)
	}
	hist, _ := f.gw.settingsStore().History(ctx, 5)
	if len(hist) != 2 || hist[0].By != "owner" || !strings.HasPrefix(hist[0].Source, "client:") {
		t.Errorf("history = %+v", hist)
	}
}

package gateway

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"conduit/internal/configui"
)

func TestConfigEditorSnapshotHidesSecrets(t *testing.T) {
	f := newReloadFixture(t)
	s, err := f.gw.ConfigEditor().Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	all, _ := json.Marshal([]interface{}{s.Raw, s.Effective})
	if strings.Contains(string(all), reloadSecret) {
		t.Fatal("snapshot holds the expanded secret")
	}
	if !strings.Contains(string(all), "${CONDUIT_TEST_ZAI_KEY}") {
		t.Error("the ${VAR} reference is not shown")
	}
	if s.Locked([]string{"tool_policy", "mode"}) == "" || s.Locked([]string{"home", "enabled"}) == "" {
		t.Error("safety keys are not locked")
	}
	if s.Locked([]string{"ai", "providers", "z-ai", "model"}) != "" {
		t.Error("an ordinary key is locked")
	}
	if !s.Live([]string{"ai", "providers", "z-ai", "model"}) || s.Live([]string{"ai", "providers", "cc", "model"}) || s.Live([]string{"port"}) {
		t.Error("live hint is wrong")
	}
}

func TestConfigEditorPlanAndApply(t *testing.T) {
	f := newReloadFixture(t)
	b := f.gw.ConfigEditor()
	patch := map[string]interface{}{
		"ai":    map[string]interface{}{"providers": map[string]interface{}{"z-ai": map[string]interface{}{"timeout_seconds": 120.0}}},
		"tools": map[string]interface{}{"max_tool_chains": 30.0},
	}
	plan, err := b.Plan(context.Background(), patch)
	if err != nil {
		t.Fatal(err)
	}
	modes := map[string]string{}
	for _, c := range plan.Changes {
		modes[c.Path] = c.Mode
	}
	if modes["ai.providers.z-ai.timeout_seconds"] != configui.ModeLive || modes["tools.max_tool_chains"] != configui.ModeRestart {
		t.Fatalf("modes = %v", modes)
	}
	if data, _ := os.ReadFile(f.path); string(data) != f.orig {
		t.Fatal("plan wrote the file")
	}
	res, err := b.Apply(context.Background(), patch)
	if err != nil || !res.Applied {
		t.Fatalf("apply: %v %+v", err, res)
	}
	if got := f.gw.currentConfig().AI.Providers[0].TimeoutSeconds; got != 120 {
		t.Errorf("live timeout = %d", got)
	}
	data, _ := os.ReadFile(f.path)
	if !strings.Contains(string(data), "${CONDUIT_TEST_ZAI_KEY}") || !strings.Contains(string(data), "unknown_future_key") {
		t.Error("save lost a reference or an unknown key")
	}
}

func TestConfigEditorRefusesLockedKeys(t *testing.T) {
	f := newReloadFixture(t)
	_, err := f.gw.ConfigEditor().Apply(context.Background(), map[string]interface{}{
		"tool_policy": map[string]interface{}{"mode": "off"},
	})
	if err == nil {
		t.Fatal("tool_policy was changed through the editor")
	}
	if data, _ := os.ReadFile(f.path); string(data) != f.orig {
		t.Error("file changed")
	}
}

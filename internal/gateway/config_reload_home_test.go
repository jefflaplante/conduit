package gateway

import (
	"context"
	"strings"
	"testing"
)

// The agent cannot change home.enabled or anything under home.control
// through update_config, in any patch form, as it cannot change
// tool_policy: a prompt-injected agent must not add a lock to the allow
// list or make a garage door direct.
func TestConfigUpdate_RefusesHomeSafetyPolicy(t *testing.T) {
	f := newReloadFixture(t)
	for _, patch := range []map[string]interface{}{
		{"home.enabled": true},
		{"home.control.allow": []interface{}{"lock.front_door"}},
		{"home": map[string]interface{}{"control": map[string]interface{}{"entities": map[string]interface{}{
			"cover.garage_door": map[string]interface{}{"tier": "direct"}}}}},
		{"home.control.tiers.direct": []interface{}{"light", "cover"}},
		{"home.control.rate.global_burst": 1000.0},
		{"home": map[string]interface{}{"enabled": true, "mappings": []interface{}{}}},
		{"home": nil},
		{"home.control": nil},
		{"HOME.Control.Allow": []interface{}{"lock.front_door"}},
		{"ai.providers.z-ai.timeout_seconds": 900.0, "Home.Enabled": true},
	} {
		if _, err := f.gw.PlanConfigUpdate(context.Background(), patch); err == nil || !strings.Contains(err.Error(), "home.control") {
			t.Errorf("plan %v: err = %v, want the home safety refusal", patch, err)
		}
		if _, err := f.gw.ApplyConfigUpdate(context.Background(), patch); err == nil {
			t.Errorf("apply %v succeeded", patch)
		}
	}
	if f.file(t) != f.orig {
		t.Fatal("config file changed")
	}
}

// Other home keys are ordinary device-control settings: allowed with the
// owner's approval and flagged as sensitive.
func TestConfigUpdate_HomeMappingsAreSensitive(t *testing.T) {
	f := newReloadFixture(t)
	plan, err := f.gw.PlanConfigUpdate(context.Background(), map[string]interface{}{
		"home.mappings": []interface{}{map[string]interface{}{"id": "sensor.water_flow", "topic": "acme/water/state"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Changes) != 1 || !plan.Changes[0].SecuritySensitive || plan.Changes[0].Risk != "device control" {
		t.Fatalf("changes = %+v", plan.Changes)
	}
}

// Thread deletion settings are the owner's alone (PR #68 review, M5): the
// mode and the summary review are refused in any form, a shorter default
// retention too; a longer one is allowed.
func TestConfigUpdate_RefusesThreadDeletion(t *testing.T) {
	f := newReloadFixture(t)
	for _, patch := range []map[string]interface{}{
		{"threads.deletion": "on"},
		{"Threads.Deletion": "verbatim"},
		{"threads.summary_review_days": 1.0},
		{"threads": map[string]interface{}{"deletion": "on"}},
		{"threads.archive_retention_days": 7.0},
		{"threads": map[string]interface{}{"archive_retention_days": 30.0}},
	} {
		if _, err := f.gw.PlanConfigUpdate(context.Background(), patch); err == nil || !strings.Contains(err.Error(), "conduit config accept") {
			t.Errorf("plan %v: err = %v, want the thread deletion refusal", patch, err)
		}
	}
	if f.file(t) != f.orig {
		t.Fatal("config file changed")
	}
	if _, err := f.gw.PlanConfigUpdate(context.Background(), map[string]interface{}{"threads.archive_retention_days": 365.0}); err != nil {
		t.Fatalf("a longer retention refused: %v", err)
	}
}

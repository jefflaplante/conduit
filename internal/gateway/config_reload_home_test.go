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

// Which chains a tap may run with no turn and no prompt is the owner's
// alone: refused in any form; other surface keys are ordinary settings.
func TestConfigUpdate_RefusesTapChains(t *testing.T) {
	f := newReloadFixture(t)
	for _, patch := range []map[string]interface{}{
		{"surface.list.tap_chains": []interface{}{"purge-all"}},
		{"Surface.List.Tap_Chains": []interface{}{"purge-all"}},
		{"surface.list.tap_chains.0": "purge-all"},
		{"surface.list": map[string]interface{}{"tap_chains": []interface{}{"purge-all"}}},
		{"surface": map[string]interface{}{"list": map[string]interface{}{"tap_chains": []interface{}{"purge-all"}}}},
	} {
		if _, err := f.gw.PlanConfigUpdate(context.Background(), patch); err == nil || !strings.Contains(err.Error(), "surface.list.tap_chains") || !strings.Contains(err.Error(), "conduit chain approve") {
			t.Errorf("plan %v: err = %v, want the tap chains refusal", patch, err)
		}
	}
	if f.file(t) != f.orig {
		t.Fatal("config file changed")
	}
	if _, err := f.gw.PlanConfigUpdate(context.Background(), map[string]interface{}{"surface.max_nodes": 500.0}); err != nil {
		t.Fatalf("another surface key refused: %v", err)
	}
}

// Where secret-bearing archives go, and whether they hold secrets, is the
// owner's alone (PR #71 review): refused in any form; other backup keys
// are ordinary sensitive settings.
func TestConfigUpdate_RefusesBackupTarget(t *testing.T) {
	f := newReloadFixture(t)
	for _, patch := range []map[string]interface{}{
		{"maintenance.backups.dir": "/srv/elsewhere"},
		{"Maintenance.Backups.No_Secrets": true},
		{"maintenance.backups": map[string]interface{}{"dir": "/srv/elsewhere"}},
		{"maintenance": map[string]interface{}{"backups": map[string]interface{}{"no_secrets": true}}},
	} {
		if _, err := f.gw.PlanConfigUpdate(context.Background(), patch); err == nil || !strings.Contains(err.Error(), "conduit config accept") {
			t.Errorf("plan %v: err = %v, want the backup target refusal", patch, err)
		}
	}
	if f.file(t) != f.orig {
		t.Fatal("config file changed")
	}
	plan, err := f.gw.PlanConfigUpdate(context.Background(), map[string]interface{}{"maintenance.backups.keep_daily": 3.0})
	if err != nil {
		t.Fatalf("keep_daily refused: %v", err)
	}
	if len(plan.Changes) != 1 || !strings.Contains(plan.Changes[0].Risk, "archives containing secrets") {
		t.Fatalf("changes = %+v", plan.Changes)
	}
}

// Deleting data by age is the owner's alone (Phase C, coordinator
// decision): every maintenance.retention key and every retention task's
// policy are refused in any form, flattened object patches included;
// other task settings stay ordinary.
func TestConfigUpdate_RefusesRetention(t *testing.T) {
	f := newReloadFixture(t)
	for _, patch := range []map[string]interface{}{
		{"maintenance.retention.sessions": map[string]interface{}{"telegram_": 30.0}},
		{"Maintenance.Retention.Sessions.web": 30.0},
		{"maintenance.retention": map[string]interface{}{"brain_archive_days": 90.0}},
		{"maintenance.retention.dlq_days": 14.0},
		{"maintenance": map[string]interface{}{"retention": map[string]interface{}{"sessions": map[string]interface{}{"tui_": 7.0}}}},
		{"maintenance.scheduler.tasks.session_retention_human.policy": "on"},
		{"maintenance.scheduler.tasks.dlq_retention.policy": "on"},
		{"maintenance.scheduler.tasks": map[string]interface{}{"brain_archive_retention": map[string]interface{}{"policy": "on"}}},
		{"maintenance": map[string]interface{}{"scheduler": map[string]interface{}{"tasks": map[string]interface{}{"alert_history_retention": map[string]interface{}{"policy": "on"}}}}},
	} {
		if _, err := f.gw.PlanConfigUpdate(context.Background(), patch); err == nil || !strings.Contains(err.Error(), "conduit config accept") {
			t.Errorf("plan %v: err = %v, want the retention refusal", patch, err)
		}
	}
	if f.file(t) != f.orig {
		t.Fatal("config file changed")
	}
	for _, patch := range []map[string]interface{}{
		{"maintenance.scheduler.tasks.dlq_retention.every": "48h"},
		{"maintenance.scheduler.tasks.tokens_prune.policy": "report"},
	} {
		if _, err := f.gw.PlanConfigUpdate(context.Background(), patch); err != nil {
			t.Fatalf("%v refused: %v", patch, err)
		}
	}
}

// How soon and how often swipes on list rows run the agent is a cost
// limit, and the owner's alone: refused in any form.
func TestConfigUpdate_RefusesListAgent(t *testing.T) {
	f := newReloadFixture(t)
	for _, patch := range []map[string]interface{}{
		{"surface.list.agent.turns_per_hour": 120.0},
		{"Surface.List.Agent.Now_Seconds": 1.0},
		{"surface.list.agent": map[string]interface{}{"soon_seconds": 10.0}},
		{"surface.list": map[string]interface{}{"agent": map[string]interface{}{"turns_per_hour": 100.0}}},
		{"surface": map[string]interface{}{"list": map[string]interface{}{"agent": map[string]interface{}{"lazy_seconds": 60.0}}}},
	} {
		if _, err := f.gw.PlanConfigUpdate(context.Background(), patch); err == nil || !strings.Contains(err.Error(), "surface.list.agent") || !strings.Contains(err.Error(), "conduit config accept") {
			t.Errorf("plan %v: err = %v, want the list agent refusal", patch, err)
		}
	}
	if f.file(t) != f.orig {
		t.Fatal("config file changed")
	}
	if _, err := f.gw.PlanConfigUpdate(context.Background(), map[string]interface{}{"surface.max_nodes": 500.0}); err != nil {
		t.Fatalf("another surface key refused: %v", err)
	}
}

// A plugin entry names a program the gateway runs, so the plugins section
// is the owner's alone: refused in any form, and locked in the editor.
func TestConfigUpdate_RefusesPlugins(t *testing.T) {
	f := newReloadFixture(t)
	for _, patch := range []map[string]interface{}{
		{"plugins.entries": []interface{}{map[string]interface{}{"name": "acme", "path": "/opt/acme"}}},
		{"Plugins": map[string]interface{}{"entries": []interface{}{}}},
		{"plugins": map[string]interface{}{"entries": []interface{}{map[string]interface{}{"name": "acme", "path": "/opt/acme"}}}},
	} {
		if _, err := f.gw.PlanConfigUpdate(context.Background(), patch); err == nil || !strings.Contains(err.Error(), "plugins cannot be changed") {
			t.Errorf("plan %v: err = %v, want the plugins refusal", patch, err)
		}
	}
	if f.file(t) != f.orig {
		t.Fatal("config file changed")
	}
	if configEditorLock([]string{"plugins", "entries"}) == "" {
		t.Error("config editor does not lock plugins")
	}
}

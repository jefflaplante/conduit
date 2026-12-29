package home

import (
	"context"
	"strings"
	"testing"

	"conduit/internal/entities"
)

// Scenes and scripts (home contract v1.5): run always goes through the
// approval gate, whatever the tier, and never runs from a turn without a
// person in it.

func addRunEntities(t *testing.T, h *harness) {
	t.Helper()
	h.home.apply(t,
		entities.Entity{ID: "scene.movie_night", Name: "Movie night", State: "idle", Available: true, Controllable: true,
			Capabilities: []string{entities.CapRun}, Attributes: map[string]any{"last_run": "2026-01-01T10:00:00Z"}, Identity: "fake:scene"},
		entities.Entity{ID: "script.goodnight", Name: "Goodnight", State: "running", Available: true, Controllable: true,
			Capabilities: []string{entities.CapRun}, Identity: "fake:script"},
	)
}

// setDirect makes both run entities direct, the weakest tier.
func setDirect(t *testing.T, h *harness) {
	t.Helper()
	pol, err := entities.NewPolicy(entities.ControlConfig{
		Allow:    []string{"lock.front_door", "alarm_control_panel.house"},
		Entities: map[string]entities.EntityOverride{"scene.movie_night": {Tier: entities.TierDirect}, "script.goodnight": {Tier: entities.TierDirect}},
	})
	if err != nil {
		t.Fatal(err)
	}
	h.home.reg.SetPolicy(pol)
}

func TestActRunNeedsApproval(t *testing.T) {
	for _, c := range []struct {
		entity, text string
		direct       bool
	}{
		{"scene.movie_night", "Activate “Movie night” (scene.movie_night)", false},
		{"script.goodnight", "Run “Goodnight” (script.goodnight)", false},
		// Direct and exempt: still no shortcut.
		{"scene.movie_night", "Activate “Movie night” (scene.movie_night)", true},
		{"script.goodnight", "Run “Goodnight” (script.goodnight)", true},
	} {
		h := newHarness(t)
		addRunEntities(t, h)
		h.home.exempt[c.entity] = true
		if c.direct {
			setDirect(t, h)
			if e, _ := h.home.reg.Get(c.entity); e.Tier != entities.TierDirect {
				t.Fatalf("tier %s", e.Tier)
			}
		}
		res := h.run(t, h.interactive(), act(c.entity, "run", nil))
		if !res.Success || res.Data["approval_status"] != "pending" || len(h.home.src.sent()) != 0 {
			t.Fatalf("%s direct=%v: %+v", c.entity, c.direct, res)
		}
		prompt := h.approve(t)
		if !strings.Contains(prompt, c.text) {
			t.Errorf("prompt lacks %q:\n%s", c.text, prompt)
		}
		sent := h.home.src.sent()
		if len(sent) != 1 || sent[0].Entity != c.entity || sent[0].Action != entities.ActionRun || sent[0].Value != nil {
			t.Fatalf("sent %+v", sent)
		}
	}
}

func TestActRunNeverFromNonInteractive(t *testing.T) {
	for _, direct := range []bool{false, true} {
		for _, src := range []string{"cron", "heartbeat", "subagent", "mcp", "websocket_automation"} {
			h := newHarness(t)
			addRunEntities(t, h)
			h.home.exempt["scene.movie_night"] = true
			if direct {
				setDirect(t, h)
			}
			res := h.run(t, h.nonInteractive(src), act("scene.movie_night", "run", nil))
			if res.Success || errType(res) != "refused_noninteractive" || !strings.Contains(res.Error, "scene, script or automation") ||
				len(h.home.src.sent()) != 0 || len(h.noticeTexts()) != 0 {
				t.Errorf("%s direct=%v: %+v", src, direct, res)
			}
			if a := h.home.auditLog(); len(a) != 1 || a[0].result != "refused_noninteractive" || a[0].action != "run" {
				t.Errorf("%s audit %+v", src, a)
			}
		}
	}
}

func TestActRunInvalid(t *testing.T) {
	h := newHarness(t)
	addRunEntities(t, h)
	for _, args := range []map[string]interface{}{
		act("scene.movie_night", "run", map[string]interface{}{"transition": float64(2)}),
		act("script.goodnight", "run", map[string]interface{}{"variables": "x"}),
		act("script.goodnight", "turn_off", nil),
		act("scene.movie_night", "turn_on", nil),
		act("light.kitchen_ceiling", "run", nil),
	} {
		res := h.run(t, h.interactive(), args)
		if res.Success || errType(res) != entities.CodeInvalid {
			t.Errorf("%v: %+v", args, res)
		}
	}
	if len(h.home.src.sent()) != 0 || len(h.noticeTexts()) != 0 {
		t.Error("an invalid run went somewhere")
	}
}

func TestRunClassifyListDescribe(t *testing.T) {
	h := newHarness(t)
	addRunEntities(t, h)
	for entity, class := range map[string]string{"scene.movie_night": "home.scene.run", "script.goodnight": "home.script.run"} {
		got := h.tool.ClassifyActions(context.Background(), act(entity, "run", nil))
		if len(got) != 1 || got[0].Class != class || got[0].Target != entity {
			t.Errorf("%s: %+v", entity, got)
		}
	}
	res := h.run(t, h.interactive(), map[string]interface{}{"action": "list", "domain": "scene"})
	_, all := listLines(t, res)
	if len(all) != 1 || all[0].ID != "scene.movie_night" || all[0].State != "idle" || all[0].Tier != entities.TierConfirm ||
		all[0].Attributes["last_run"] != "2026-01-01T10:00:00Z" {
		t.Errorf("list %+v", all)
	}
	res = h.run(t, h.interactive(), map[string]interface{}{"action": "get", "entities": []interface{}{"script.goodnight"}})
	if !res.Success || !strings.Contains(res.Content, `"running"`) || !strings.Contains(res.Content, `"run"`) {
		t.Errorf("get %s", res.Content)
	}
	res = h.run(t, h.interactive(), map[string]interface{}{"action": "describe"})
	for _, want := range []string{"scene, script", "run, with no value", "scenes, scripts and automations (confirm by default)"} {
		if !strings.Contains(res.Content, want) {
			t.Errorf("describe lacks %q", want)
		}
	}
	if !strings.Contains(h.tool.Description(), "scenes, scripts and automations") {
		t.Error("description does not mention scenes and scripts")
	}
}

package gateway

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"conduit/internal/approval"
	"conduit/internal/entities"
	"conduit/internal/entities/ha"
	"conduit/internal/policy"
	"conduit/internal/tools/home"
	"conduit/internal/tools/types"
)

// Home Assistant scenes and scripts (home contract v1.5).

const (
	haScene  = "scene.movie_night"
	haScript = "script.goodnight"
)

// addHAScenes feeds a scene and a script to the harness's Home Assistant
// source and waits until both are taken.
func addHAScenes(t *testing.T, hh *haHarness) {
	t.Helper()
	if err := hh.w.src.HandleStates([]ha.StateEvent{
		{EntityID: haScene, State: "2026-01-01T09:30:00+00:00", Attributes: haAttrs(t, `{"friendly_name":"Movie night","entity_id":["light.living_room"]}`)},
		{EntityID: haScript, State: "off", Attributes: haAttrs(t, `{"friendly_name":"Goodnight","last_triggered":null,"mode":"single"}`)},
	}); err != nil {
		t.Fatal(err)
	}
	hh.waitTaken(t, haScene)
	hh.waitTaken(t, haScript)
}

// A scene and a script are in the snapshot with capability run and tier
// confirm; a tap needs a confirmation with the gateway's prompt, then is
// exactly one service call with entity_id alone.
func TestHASceneScriptSnapshotAndRun(t *testing.T) {
	hh := newHAHarness(t, false)
	addHAScenes(t, hh)
	hh.setCanvas(t, hh.key, append(append([]string(nil), haShown...), haScene, haScript)...)
	c := hh.client(t, "owner", hh.key)
	got := frameEntities(hh.entityFrame(t, c))
	for id, state := range map[string]string{haScene: "idle", haScript: "idle"} {
		e := got[id]
		if e == nil || e["state"] != state || e["tier"] != "confirm" || e["controllable"] != true || e["available"] != true ||
			!reflect.DeepEqual(e["capabilities"], []interface{}{"run"}) {
			t.Fatalf("%s in snapshot: %v", id, e)
		}
	}
	if a, _ := got[haScene]["attributes"].(map[string]interface{}); a["last_run"] != "2026-01-01T09:30:00Z" || len(a) != 1 {
		t.Errorf("scene attributes %v", a)
	}

	for _, tc := range []struct{ id, prompt, domain string }{
		{haScene, "Activate “Movie night” (scene.movie_night)?", "scene"},
		{haScript, "Run “Goodnight” (script.goodnight)?", "script"},
	} {
		before := len(hh.caller.recorded())
		r := hh.command(t, c, entityCmd("r1", tc.id, "run", "", "", ""))
		tok, _ := r["confirm_token"].(string)
		if r["ok"] != false || r["needs"] != "confirm" || r["prompt"] != tc.prompt || tok == "" {
			t.Fatalf("%s first step %v", tc.id, r)
		}
		if len(hh.caller.recorded()) != before {
			t.Fatal("called before the confirmation")
		}
		r = hh.command(t, c, entityCmd("r2", tc.id, "run", "", tok, ""))
		wantEntityResult(t, r, "r2", tc.id, "ok")
		calls := hh.caller.recorded()
		if len(calls) != before+1 {
			t.Fatalf("%d calls", len(calls)-before)
		}
		last := calls[len(calls)-1]
		if last.domain != tc.domain || last.service != "turn_on" || !reflect.DeepEqual(last.data, map[string]any{"entity_id": tc.id}) {
			t.Errorf("call %+v", last)
		}
		if budget := map[string]time.Duration{haScene: haSceneCommandTimeout, haScript: haCommandTimeout}[tc.id]; last.left > budget || last.left < budget-2*time.Second {
			t.Errorf("%s budget %s, want %s", tc.id, last.left, budget)
		}
	}
	// A value or another action is invalid and calls nothing.
	before := len(hh.caller.recorded())
	for _, tc := range []struct{ action, value string }{{"run", `{"variables":{"a":1}}`}, {"turn_on", ""}, {"toggle", ""}} {
		r := hh.command(t, c, entityCmd("bad", haScript, tc.action, tc.value, "", ""))
		wantEntityResult(t, r, "bad", haScript, "invalid")
	}
	if len(hh.caller.recorded()) != before {
		t.Error("an invalid run was called")
	}
	// The audit carries the classes home.scene.run and home.script.run.
	classes := map[string]bool{}
	for _, rec := range hh.audit.records() {
		if strings.HasPrefix(rec.Purpose, "result=ok ") {
			classes[rec.Class] = true
		}
	}
	if !classes["home.scene.run"] || !classes["home.script.run"] {
		t.Errorf("audited classes %v", classes)
	}
	// A scene waits for its devices: 9 s and the slow-command bound; a
	// script returns once started: the ordinary 5 s.
	if !hh.h.slowCommand(haScene) || hh.h.commandTimeout(haScene, nil) != 9*time.Second {
		t.Error("a scene is not a slow 9 s Home Assistant command")
	}
	if hh.h.slowCommand(haScript) || hh.h.commandTimeout(haScript, nil) != 5*time.Second {
		t.Error("a script is not an ordinary 5 s Home Assistant command")
	}
}

// The budgets are injectable: a scene waits longer than a script (no real
// 9 s wait here), and a scene that never answers is "no answer in time".
func TestHASceneBudget(t *testing.T) {
	hh := newHAHarness(t, false)
	addHAScenes(t, hh)
	pol, err := entities.NewPolicy(entities.ControlConfig{Entities: map[string]entities.EntityOverride{
		haScene: {Tier: entities.TierDirect}, haScript: {Tier: entities.TierDirect}}})
	if err != nil {
		t.Fatal(err)
	}
	hh.h.reg.SetPolicy(pol)
	hh.h.haTimeout, hh.h.sceneTimeout = 60*time.Millisecond, 2*time.Second
	hh.setCanvas(t, hh.key, haScene, haScript)
	c := hh.client(t, "owner", hh.key)
	hh.caller.set(nil, 150*time.Millisecond) // longer than the ordinary budget
	wantEntityResult(t, hh.command(t, c, entityCmd("b1", haScene, "run", "", "", "")), "b1", haScene, "ok")
	r := hh.command(t, c, entityCmd("b2", haScript, "run", "", "", ""))
	wantEntityResult(t, r, "b2", haScript, "unavailable")
	hh.h.sceneTimeout = 60 * time.Millisecond
	hh.caller.set(nil, time.Minute)
	r = hh.command(t, c, entityCmd("b3", haScene, "run", "", "", ""))
	wantEntityResult(t, r, "b3", haScene, "unavailable")
	if r["error"] != "No answer in time; it may still have gone through." {
		t.Errorf("scene without an answer: %v", r)
	}
}

// The tool policy table applies to run like any other home class.
func TestHASceneRunPolicy(t *testing.T) {
	hh := newHAHarness(t, false)
	addHAScenes(t, hh)
	hh.setCanvas(t, hh.key, haScene, haScript)
	c := hh.client(t, "owner", hh.key)
	hh.setPolicy(map[string]policy.Decision{"home.scene": policy.Deny, "home.script": policy.Ask})
	wantEntityResult(t, hh.command(t, c, entityCmd("p1", haScene, "run", "", "", "")), "p1", haScene, "denied")
	wantEntityResult(t, hh.command(t, c, entityCmd("p2", haScript, "run", "", "", "")), "p2", haScript, "denied")
	if n := len(hh.caller.recorded()); n != 0 {
		t.Errorf("%d calls", n)
	}
	// The startup probe names both classes when Home Assistant is configured.
	hh.gw.warnHomePolicy()
	logs := hh.logs.String()
	if !strings.Contains(logs, "home.scene.run=deny") || !strings.Contains(logs, "home.script.run=ask") {
		t.Errorf("probe:\n%s", logs)
	}
}

// A scene referenced only through `source` gets state but a tap on it is
// not_shown.
func TestHASceneSourceOnlyNotShown(t *testing.T) {
	hh := newHAHarness(t, false)
	addHAScenes(t, hh)
	hh.setScene(t, hh.key, sourceNode("metric", haScene, "last_run"))
	c := hh.client(t, "owner", hh.key)
	if ids := frameIDs(hh.entityFrame(t, c)); !reflect.DeepEqual(ids, []string{haScene}) {
		t.Fatalf("snapshot %v", ids)
	}
	wantEntityResult(t, hh.command(t, c, entityCmd("s1", haScene, "run", "", "", "")), "s1", haScene, "not_shown")
	if n := len(hh.caller.recorded()); n != 0 {
		t.Errorf("%d calls", n)
	}
}

// The Home tool over the gateway: run has no topic and no exemption,
// needs approval (without an approver it fails closed) and never runs
// from a non-interactive turn, even when the scene is direct.
func TestHASceneHomeTool(t *testing.T) {
	hh := newHAHarness(t, false)
	addHAScenes(t, hh)
	pol, err := entities.NewPolicy(entities.ControlConfig{Entities: map[string]entities.EntityOverride{haScene: {Tier: entities.TierDirect}}})
	if err != nil {
		t.Fatal(err)
	}
	hh.h.reg.SetPolicy(pol)
	p, err := hh.gw.HomePrepare(entities.Command{Entity: haScene, Action: entities.ActionRun})
	if err != nil || p.Topic != "" || p.Exempt || p.Tier != entities.TierDirect || p.Text != "Activate “Movie night” (scene.movie_night)" {
		t.Fatalf("prepared %+v %v", p, err)
	}
	tool := home.NewTool(&types.ToolServices{Home: hh.gw})
	args := map[string]interface{}{"action": "act", "entity": haScene, "command": "run"}
	base := types.WithRequestContext(context.Background(), "telegram", "owner", "s1")
	interactive := approval.WithInteractiveOrigin(base, approval.Origin{Source: "telegram", ChannelID: "telegram", UserID: "owner", SessionKey: "s1"})
	for name, ctx := range map[string]context.Context{
		"interactive, no approver": interactive,
		"cron":                     approval.WithNonInteractive(base, "cron"),
	} {
		res, err := tool.Execute(ctx, args)
		if err != nil || res.Success {
			t.Errorf("%s: %+v %v", name, res, err)
		}
	}
	if n := len(hh.caller.recorded()); n != 0 {
		t.Errorf("%d calls without approval", n)
	}
	// After approval (what the tool's gate runs) it is one call.
	if res := hh.gw.HomeExecute(context.Background(), p.Prepared, types.HomeCaller{Interactive: true, Approved: true}); !res.OK {
		t.Fatalf("approved run: %+v", res)
	}
	if calls := hh.caller.recorded(); len(calls) != 1 || calls[0].service != "turn_on" || len(calls[0].data) != 1 {
		t.Errorf("calls %+v", calls)
	}
}

// HomeExecute itself refuses run unless the caller was approved in an
// interactive turn, whoever calls it.
func TestHASceneHomeExecuteNeedsApprovedInteractive(t *testing.T) {
	hh := newHAHarness(t, false)
	addHAScenes(t, hh)
	p, err := hh.gw.HomePrepare(entities.Command{Entity: haScript, Action: entities.ActionRun})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []types.HomeCaller{
		{}, {Interactive: true}, {Approved: true}, {Approved: true, Source: "cron", SessionKey: "cron_job1"},
	} {
		res := hh.gw.HomeExecute(context.Background(), p.Prepared, c)
		if res.OK || res.Code != entities.CodeDenied {
			t.Errorf("caller %+v: %+v", c, res)
		}
	}
	if n := len(hh.caller.recorded()); n != 0 {
		t.Fatalf("%d calls", n)
	}
	if !strings.Contains(hh.logs.String(), "result=refused_unapproved") {
		t.Error("refusal not audited")
	}
	if res := hh.gw.HomeExecute(context.Background(), p.Prepared, types.HomeCaller{Approved: true, Interactive: true}); !res.OK {
		t.Fatalf("approved interactive run: %+v", res)
	}
	// Other actions are unchanged: the Home tool gates them.
	lp, err := hh.gw.HomePrepare(entities.Command{Entity: "light.living_room", Action: "turn_off"})
	if err != nil {
		t.Fatal(err)
	}
	if res := hh.gw.HomeExecute(context.Background(), lp.Prepared, types.HomeCaller{Interactive: true}); !res.OK {
		t.Errorf("light: %+v", res)
	}
}

// Installs without scenes or scripts see exactly what they saw before:
// no entry has the run capability or a last_run attribute.
func TestHANoScenesFramesUnchanged(t *testing.T) {
	hh := newHAHarness(t, false)
	c := hh.client(t, "owner", hh.key)
	m := hh.entityFrame(t, c)
	want := append([]string(nil), haShown...)
	sort.Strings(want)
	if ids := frameIDs(m); !reflect.DeepEqual(ids, want) {
		t.Fatalf("snapshot %v, want %v", ids, want)
	}
	for id, e := range frameEntities(m) {
		caps, _ := e["capabilities"].([]interface{})
		for _, cp := range caps {
			if cp == "run" {
				t.Errorf("%s has run", id)
			}
		}
		if a, _ := e["attributes"].(map[string]interface{}); a["last_run"] != nil {
			t.Errorf("%s has last_run", id)
		}
	}
}

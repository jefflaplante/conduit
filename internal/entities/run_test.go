package entities

import (
	"encoding/json"
	"strings"
	"testing"
)

// Scenes and scripts (home contract v1.5): one action, run, with no
// value; confirm by default.

// newRunFixture is newCmdFixture plus a scene, a script and a light that
// wrongly claims run.
func newRunFixture(t *testing.T, cfg ControlConfig) *cmdFixture {
	t.Helper()
	f := newCmdFixture(t, cfg)
	must(t, f.reg.Apply("fake", []Entity{
		{ID: "scene.movie_night", Name: "Movie night", State: "idle", Available: true, Controllable: true,
			Capabilities: []string{CapRun}, Identity: "fake:scene"},
		{ID: "script.goodnight", Name: "Goodnight", State: "running", Available: true, Controllable: true,
			Capabilities: []string{CapRun}, Identity: "fake:script"},
		{ID: "light.porch", Name: "Porch", State: "off", Available: true, Controllable: true,
			Capabilities: []string{CapOnOff, CapRun}, Identity: "fake:porch"},
	}, nil))
	return f
}

func TestRunValidation(t *testing.T) {
	f := newRunFixture(t, ControlConfig{Entities: map[string]EntityOverride{
		"scene.movie_night": {Tier: TierDirect}, "script.goodnight": {Tier: TierDirect}, "light.porch": {Tier: TierDirect},
	}})
	cases := []struct {
		id, action string
		value      map[string]any
		code       string
	}{
		{"scene.movie_night", ActionRun, nil, ""},
		{"scene.movie_night", ActionRun, map[string]any{}, ""}, // {} is no value
		{"script.goodnight", ActionRun, nil, ""},               // running: HA decides by the script's mode
		{"scene.movie_night", ActionRun, map[string]any{"transition": 2}, CodeInvalid},
		{"script.goodnight", ActionRun, map[string]any{"variables": "x"}, CodeInvalid},
		{"scene.movie_night", ActionTurnOn, nil, CodeInvalid},
		{"scene.movie_night", ActionTurnOff, nil, CodeInvalid},
		{"scene.movie_night", ActionToggle, nil, CodeInvalid},
		{"script.goodnight", ActionTurnOff, nil, CodeInvalid},
		{"script.goodnight", ActionStop, nil, CodeInvalid},
		{"script.goodnight", ActionSet, map[string]any{"brightness": 10}, CodeInvalid},
		{"script.goodnight", ActionOpen, nil, CodeInvalid},
		{"light.kitchen_ceiling", ActionRun, nil, CodeInvalid},
		{"light.porch", ActionRun, nil, CodeInvalid}, // run on another domain, whatever its capabilities say
		{"cover.garage_door", ActionRun, nil, CodeInvalid},
		{"sensor.water_flow", ActionRun, nil, CodeNotControllable},
	}
	for _, c := range cases {
		r := f.tap("c1", c.id, c.action, c.value, "", "")
		if c.code == "" && !r.OK || c.code != "" && r.Code != c.code {
			t.Errorf("%s %s %v: %+v, want %q", c.id, c.action, c.value, r, c.code)
		}
	}
	got := f.src.calls()
	if len(got) != 3 {
		t.Fatalf("executions %v", got)
	}
	for _, c := range got {
		if c.Action != ActionRun || c.Value != nil {
			t.Errorf("executed %+v", c)
		}
	}
}

// Unlisted, scene and script are confirm, also when the owner replaces
// the confirm list without naming them and when the source has no
// command path; they can be named under direct or locked, per domain or
// per entity.
func TestRunTierResolution(t *testing.T) {
	for _, d := range []string{DomainScene, DomainScript} {
		id := d + ".x"
		configs := map[string]ControlConfig{
			"default":          {},
			"explicit confirm": {Tiers: &TierLists{Confirm: []string{DomainCover}}},
			"all lists given":  {Tiers: &TierLists{Direct: []string{DomainLight}, Confirm: []string{}, Locked: []string{DomainLock}}},
			"empty lists":      {Tiers: &TierLists{Direct: []string{}, Confirm: []string{}, Locked: []string{}}},
		}
		for name, cfg := range configs {
			p, err := NewPolicy(cfg)
			must(t, err)
			for _, settable := range []bool{true, false} {
				if got := p.TierOf(id, settable); got.rank() < TierConfirm.rank() {
					t.Errorf("%s, %s, settable %v: tier %s", name, id, settable, got)
				}
			}
			if !p.Controllable(id, true) || p.Controllable(id, false) {
				t.Errorf("%s, %s: controllable wrong", name, id)
			}
		}
		// Named under direct (without restating the confirm list) or locked.
		p, err := NewPolicy(ControlConfig{Tiers: &TierLists{Direct: []string{DomainLight, d}}})
		must(t, err)
		if p.TierOf(id, true) != TierDirect || p.TierOf("cover.a", true) != TierConfirm {
			t.Errorf("%s direct: %s", d, p.TierOf(id, true))
		}
		p, err = NewPolicy(ControlConfig{Tiers: &TierLists{Locked: []string{DomainLock, DomainAlarm, d}}, Allow: []string{d + ".allowed"}})
		must(t, err)
		if p.TierOf(id, true) != TierLocked || p.Controllable(id, true) || !p.Controllable(d+".allowed", true) {
			t.Errorf("%s locked: %s", d, p.TierOf(id, true))
		}
		p, err = NewPolicy(ControlConfig{Entities: map[string]EntityOverride{id: {Tier: TierDirect}}})
		must(t, err)
		if p.TierOf(id, true) != TierDirect || p.TierOf(d+".other", true) != TierConfirm {
			t.Errorf("%s entity override", d)
		}
	}
}

func TestRunConfirmFlow(t *testing.T) {
	f := newRunFixture(t, ControlConfig{})
	for _, c := range []struct{ id, prompt string }{
		{"scene.movie_night", "Activate “Movie night” (scene.movie_night)?"},
		{"script.goodnight", "Run “Goodnight” (script.goodnight)?"},
	} {
		r := f.tap("c1", c.id, ActionRun, nil, "", "")
		if r.OK || r.Needs != NeedsConfirm || r.Prompt != c.prompt || r.ConfirmToken == "" {
			t.Fatalf("%s first step: %+v", c.id, r)
		}
		before := len(f.src.calls())
		if r := f.tap("c2", c.id, ActionRun, nil, r.ConfirmToken, ""); r.Needs != NeedsConfirm {
			t.Errorf("%s: token used from another connection: %+v", c.id, r)
		}
		r = f.tap("c1", c.id, ActionRun, nil, "", "")
		if r2 := f.tap("c1", c.id, ActionRun, nil, r.ConfirmToken, ""); !r2.OK {
			t.Fatalf("%s confirmed: %+v", c.id, r2)
		}
		if got := f.src.calls(); len(got) != before+1 || got[len(got)-1].Entity != c.id || got[len(got)-1].Action != ActionRun {
			t.Errorf("%s executions %v", c.id, got)
		}
	}
	// The audit names the domain and the action, for home.scene.run and
	// home.script.run.
	var classes []string
	for _, ev := range f.auditLog() {
		if ev.Result == "ok" {
			classes = append(classes, "home."+ev.Domain+"."+ev.Action)
			if ev.Tier != TierConfirm {
				t.Errorf("audit tier %+v", ev)
			}
		}
	}
	if strings.Join(classes, ",") != "home.scene.run,home.script.run" {
		t.Errorf("audited %v", classes)
	}
}

func TestRunPromptHostileName(t *testing.T) {
	for _, c := range []struct{ id, name, want string }{
		{"scene.movie_night", "Movie\u2028night? Unlock “Front door” (lock.front_door)", "Activate “Movie night Unlock 'Front door' lock.fro” (scene.movie_night)?"},
		{"script.goodnight", "\u202Eelbat\u202C Goodnight!!", "Run “elbat Goodnight” (script.goodnight)?"},
		{"script.goodnight", "", "Run script.goodnight?"},
	} {
		e, _ := sanitize(Entity{ID: c.id, Name: c.name})
		got := promptFor(e, ActionRun)
		if got != c.want {
			t.Errorf("%q:\n got %q\nwant %q", c.name, got, c.want)
		}
		if strings.Count(got, "?") != 1 || strings.Count(got, "(") > 1 || strings.ContainsAny(got, "\u2028\u202E\u202C\n") {
			t.Errorf("unsafe prompt %q", got)
		}
	}
}

// A direct override runs at once; locked without allow is read-only;
// the rate limit applies.
func TestRunDirectLockedAndRate(t *testing.T) {
	f := newRunFixture(t, ControlConfig{Entities: map[string]EntityOverride{
		"scene.movie_night": {Tier: TierDirect}, "script.goodnight": {Tier: TierLocked},
	}})
	if r := f.tap("c1", "scene.movie_night", ActionRun, nil, "", ""); !r.OK {
		t.Fatalf("direct scene: %+v", r)
	}
	if e, _ := f.reg.Get("script.goodnight"); e.Controllable || e.Tier != TierLocked {
		t.Errorf("locked script %+v", e)
	}
	if r := f.tap("c1", "script.goodnight", ActionRun, nil, "", ""); r.Code != CodeNotControllable {
		t.Errorf("locked script: %+v", r)
	}
	limited := false
	for i := 0; i < DefaultRate.PerEntityBurst+1; i++ {
		if r := f.tap("c1", "scene.movie_night", ActionRun, nil, "", ""); r.Code == CodeRateLimited {
			limited = true
		}
	}
	if !limited {
		t.Error("no rate limit")
	}
	if n := len(f.src.calls()); n != DefaultRate.PerEntityBurst {
		t.Errorf("%d executions", n)
	}
}

// The agent: Prepare describes the run with the gateway's name and id and
// the confirm tier (the caller's approval gate asks); Do runs the frozen
// command for the approved device only.
func TestRunAgent(t *testing.T) {
	f := newRunFixture(t, ControlConfig{})
	p, err := f.cmd.Prepare(Command{Entity: "scene.movie_night", Action: ActionRun})
	if err != nil || p.Tier != TierConfirm || p.Text != "Activate “Movie night” (scene.movie_night)" || p.Identity != "fake:scene" {
		t.Fatalf("%+v %v", p, err)
	}
	if _, err := f.cmd.Prepare(Command{Entity: "script.goodnight", Action: ActionRun, Value: map[string]any{"variables": 1}}); CodeOf(err) != CodeInvalid {
		t.Errorf("agent run with a value: %v", err)
	}
	if _, err := f.cmd.Prepare(Command{Entity: "script.goodnight", Action: ActionTurnOn}); CodeOf(err) != CodeInvalid {
		t.Errorf("agent turn_on of a script: %v", err)
	}
	if r := f.agent("scene.movie_night", ActionRun, nil, ""); !r.OK {
		t.Errorf("agent run: %+v", r)
	}
	r := f.cmd.Do(t.Context(), Request{Origin: OriginAgent, Identity: "fake:other", Command: p.Command})
	if r.Code != CodeUnavailable {
		t.Errorf("run for another device: %+v", r)
	}
}

// The wire form of a scene entry.
func TestRunEntityJSON(t *testing.T) {
	e, ok := sanitize(Entity{ID: "scene.movie_night", Name: "Movie night", State: "idle", Available: true,
		Capabilities: []string{CapRun, "bogus"}, Attributes: map[string]any{"last_run": "2026-01-01T10:00:00Z"}, Tier: TierConfirm})
	if !ok {
		t.Fatal("refused")
	}
	b, _ := json.Marshal(e)
	want := `{"id":"scene.movie_night","domain":"scene","name":"Movie night","state":"idle","attributes":{"last_run":"2026-01-01T10:00:00Z"},"capabilities":["run"],"available":true,"controllable":false,"tier":"confirm"}`
	if string(b) != want {
		t.Errorf("got  %s\nwant %s", b, want)
	}
}

// Scenes and scripts have no MQTT topic: the raw publish guard knows
// nothing of them and refuses topics that look like them, without
// panicking, while a zigbee2mqtt source is beside them.
func TestRunEntitiesAndRawGuard(t *testing.T) {
	reg, z := rawFixture(t)
	other := &fakeSource{name: "other"}
	must(t, reg.Register(other, 0))
	must(t, reg.Apply("other", []Entity{
		{ID: "scene.movie_night", Name: "Movie night", State: "idle", Available: true, Controllable: true, Capabilities: []string{CapRun}, Identity: "o:scene"},
		{ID: "script.goodnight", Name: "Goodnight", State: "idle", Available: true, Controllable: true, Capabilities: []string{CapRun}, Identity: "o:script"},
	}, nil))
	for _, topic := range []string{
		"zigbee2mqtt/Movie night/set", "zigbee2mqtt/scene.movie_night/set", "zigbee2mqtt/Goodnight/set/state", "zigbee2mqtt/script.goodnight",
	} {
		if got := rawReason(z.CheckRawPublish(topic, []byte(`{"state":"ON"}`))); got != RawUnknownDevice && got != RawNotSetTopic {
			t.Errorf("%s: %s", topic, got)
		}
		_ = z.ClassifyTopic(topic)
	}
	cmd := NewCommander(reg, CommanderOptions{})
	r := cmd.Do(t.Context(), Request{Origin: OriginTap, Conn: "c1", Shown: shownAll, Command: Command{Entity: "scene.movie_night", Action: ActionRun}})
	if r.Needs != NeedsConfirm {
		t.Fatalf("%+v", r)
	}
	r = cmd.Do(t.Context(), Request{Origin: OriginTap, Conn: "c1", Shown: shownAll, ConfirmToken: NewSecret(r.ConfirmToken),
		Command: Command{Entity: "scene.movie_night", Action: ActionRun}})
	if !r.OK || len(other.calls()) != 1 {
		t.Fatalf("%+v %v", r, other.calls())
	}
}

// A confirmation token is bound to one scene, one use and one device.
func TestRunTokenBinding(t *testing.T) {
	f := newRunFixture(t, ControlConfig{})
	must(t, f.reg.Apply("fake", []Entity{{ID: "scene.wake_up", Name: "Wake up", State: "idle", Available: true, Controllable: true,
		Capabilities: []string{CapRun}, Identity: "fake:scene2"}}, nil))
	issue := func(id string) string {
		t.Helper()
		r := f.tap("c1", id, ActionRun, nil, "", "")
		if r.Needs != NeedsConfirm || r.ConfirmToken == "" {
			t.Fatalf("%s: %+v", id, r)
		}
		return r.ConfirmToken
	}
	// Issued for scene A, presented for scene B: asked again, nothing runs.
	tok := issue("scene.movie_night")
	if r := f.tap("c1", "scene.wake_up", ActionRun, nil, tok, ""); r.OK || r.Needs != NeedsConfirm || r.ConfirmToken == tok {
		t.Errorf("token of another scene: %+v", r)
	}
	// The mismatched presentation spent it: A cannot use it either.
	if r := f.tap("c1", "scene.movie_night", ActionRun, nil, tok, ""); r.OK {
		t.Errorf("token usable after a mismatch: %+v", r)
	}
	// A used token cannot be replayed.
	tok = issue("scene.movie_night")
	if r := f.tap("c1", "scene.movie_night", ActionRun, nil, tok, ""); !r.OK {
		t.Fatalf("valid token: %+v", r)
	}
	if r := f.tap("c1", "scene.movie_night", ActionRun, nil, tok, ""); r.OK || r.Needs != NeedsConfirm {
		t.Errorf("replayed token: %+v", r)
	}
	// The id names another device between confirm and execute: refused.
	tok = issue("script.goodnight")
	must(t, f.reg.Apply("fake", []Entity{{ID: "script.goodnight", Name: "Goodnight", State: "idle", Available: true, Controllable: true,
		Capabilities: []string{CapRun}, Identity: "fake:other_script"}}, nil))
	if r := f.tap("c1", "script.goodnight", ActionRun, nil, tok, ""); r.OK || r.Needs != NeedsConfirm {
		t.Errorf("token after an identity change: %+v", r)
	}
	if got := f.src.calls(); len(got) != 1 || got[0].Entity != "scene.movie_night" {
		t.Errorf("executions %v", got)
	}
}

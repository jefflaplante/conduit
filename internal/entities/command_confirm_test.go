package entities

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestCommanderConfirmFlow(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{})
	res := f.tap("c1", "cover.garage_door", ActionOpen, nil, "", "")
	if res.Needs != NeedsConfirm || res.Prompt != "Open “Garage door” (cover.garage_door)?" || !strings.HasPrefix(res.ConfirmToken, "ct_") || res.OK {
		t.Fatalf("%+v", res)
	}
	tok := res.ConfirmToken
	if r := f.tap("c1", "cover.garage_door", ActionOpen, nil, tok, ""); !r.OK {
		t.Fatalf("valid token refused: %+v", r)
	}
	// Single use.
	r := f.tap("c1", "cover.garage_door", ActionOpen, nil, tok, "")
	if r.Needs != NeedsConfirm || r.ConfirmToken == tok {
		t.Errorf("reused token: %+v", r)
	}
	if n := len(f.src.calls()); n != 1 {
		t.Errorf("%d executions", n)
	}
}

func TestCommanderTokenBinding(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{})
	pos := func(p float64) map[string]any { return map[string]any{"position": p} }
	issue := func() string {
		r := f.tap("c1", "cover.garage_door", ActionSet, pos(30), "", "")
		if r.Needs != NeedsConfirm {
			t.Fatalf("%+v", r)
		}
		return r.ConfirmToken
	}
	mismatches := []struct {
		name   string
		conn   string
		action string
		value  map[string]any
	}{
		{"other connection", "c2", ActionSet, pos(30)},
		{"changed value", "c1", ActionSet, pos(31)},
		{"other action", "c1", ActionOpen, nil},
	}
	for _, m := range mismatches {
		tok := issue()
		r := f.tap(m.conn, "cover.garage_door", m.action, m.value, tok, "")
		if r.OK || r.Needs != NeedsConfirm || r.ConfirmToken == tok {
			t.Errorf("%s: %+v", m.name, r)
		}
		// The presented token is spent even though it did not match.
		if r := f.tap("c1", "cover.garage_door", ActionSet, pos(30), tok, ""); r.OK {
			t.Errorf("%s: token usable after a mismatch", m.name)
		}
		f.clock.Add(10 * time.Second)
	}
	// Integer and float forms of the same value bind the same.
	tok := issue()
	if r := f.tap("c1", "cover.garage_door", ActionSet, map[string]any{"position": 30}, tok, ""); !r.OK {
		t.Errorf("30 vs 30.0: %+v", r)
	}
	// Expiry.
	tok = issue()
	f.clock.Add(tokenTTL)
	if r := f.tap("c1", "cover.garage_door", ActionSet, pos(30), tok, ""); r.OK || r.Needs != NeedsConfirm {
		t.Errorf("expired token: %+v", r)
	}
	if len(f.src.calls()) != 1 {
		t.Errorf("executions: %v", f.src.calls())
	}
	if r := f.tap("c1", "cover.garage_door", ActionSet, pos(30), "ct_forged", ""); r.Needs != NeedsConfirm {
		t.Errorf("forged token: %+v", r)
	}
}

func TestCommanderTokenBoundToIdentity(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{})
	r := f.tap("c1", "cover.garage_door", ActionOpen, nil, "", "")
	// The id now means a different physical device.
	e := mustGet(t, f.reg, "cover.garage_door")
	e.Identity = "fake:shed"
	must(t, f.reg.Apply("fake", []Entity{e}, nil))
	r2 := f.tap("c1", "cover.garage_door", ActionOpen, nil, r.ConfirmToken, "")
	if r2.OK || r2.Needs != NeedsConfirm {
		t.Fatalf("token for the old device accepted: %+v", r2)
	}
	if len(f.src.calls()) != 0 {
		t.Error("executed")
	}
}

func TestCommanderEmptyValueBindsLikeNone(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{})
	r := f.tap("c1", "cover.garage_door", ActionOpen, map[string]any{}, "", "")
	if r = f.tap("c1", "cover.garage_door", ActionOpen, nil, r.ConfirmToken, ""); !r.OK {
		t.Errorf("{} then absent: %+v", r)
	}
}

func TestTokenStoreLimits(t *testing.T) {
	var s tokenStore
	now := newClock().Now()
	// Per connection: the ninth token evicts that connection's oldest only.
	other, err := s.issue("victim", "v", NeedsConfirm, now)
	must(t, err)
	var first, last string
	for i := 0; i <= maxConnTokens; i++ {
		tok, err := s.issue("flood", fmt.Sprintf("b%d", i), NeedsConfirm, now)
		must(t, err)
		if i == 0 {
			first = tok
		}
		last = tok
	}
	if s.len() != maxConnTokens+1 {
		t.Errorf("%d tokens", s.len())
	}
	if consumed(&s, first, "b0", now) {
		t.Error("flooding connection kept more than its cap")
	}
	if !consumed(&s, last, fmt.Sprintf("b%d", maxConnTokens), now) || !consumed(&s, other, "v", now) {
		t.Error("newest token or another connection's token lost")
	}
	// Global cap across many connections.
	var oldest string
	for i := 0; i <= maxTokens; i++ {
		tok, err := s.issue(fmt.Sprintf("c%d", i), "x", NeedsConfirm, now)
		must(t, err)
		if i == 0 {
			oldest = tok
		}
	}
	if s.len() != maxTokens || consumed(&s, oldest, "x", now) {
		t.Errorf("global cap: %d tokens", s.len())
	}
	if consumed(&s, "", "", now) {
		t.Error("empty token accepted")
	}
	// Expired tokens are pruned on issue.
	_, err = s.issue("x", "x", NeedsConfirm, now.Add(2*tokenTTL))
	must(t, err)
	if s.len() != 1 {
		t.Errorf("%d tokens after prune", s.len())
	}
}

func TestCommanderLockAndAlarm(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{Allow: []string{"lock.front_door", "alarm_control_panel.house"}})
	// Even an allowed lock confirms every command.
	for _, action := range []string{ActionLock, ActionUnlock} {
		r := f.tap("c1", "lock.front_door", action, nil, "", "")
		want := verbs[action] + " “Front door” (lock.front_door)?"
		if r.Needs != NeedsConfirm || r.Prompt != want {
			t.Errorf("%s: %+v", action, r)
		}
		if r := f.tap("c1", "lock.front_door", action, nil, r.ConfirmToken, ""); !r.OK {
			t.Errorf("%s confirmed: %+v", action, r)
		}
	}
	// Disarm always needs a code, and a token with an empty code is not enough.
	r := f.tap("c1", "alarm_control_panel.house", ActionDisarm, nil, "", "")
	if r.Needs != NeedsCode || r.Prompt != "Enter the code to disarm “House alarm” (alarm_control_panel.house)" {
		t.Fatalf("%+v", r)
	}
	r2 := f.tap("c1", "alarm_control_panel.house", ActionDisarm, nil, r.ConfirmToken, "")
	if r2.Needs != NeedsCode || r2.ConfirmToken == r.ConfirmToken {
		t.Fatalf("empty code: %+v", r2)
	}
	f.src.setErr(&Error{Code: CodeFailed, Msg: "panel said no to 4321"}) // a source that leaks the code
	r3 := f.tap("c1", "alarm_control_panel.house", ActionDisarm, nil, r2.ConfirmToken, "4321")
	if r3.OK || r3.Code != CodeFailed || strings.Contains(r3.Error, "4321") || strings.Contains(r3.Internal.Error(), "4321") {
		t.Errorf("leaky source: %+v", r3)
	}
	if f.src.lastCode() != "4321" {
		t.Error("code not passed to the source")
	}
	f.src.setErr(nil)
	r = f.tap("c1", "alarm_control_panel.house", ActionDisarm, nil, "", "")
	if r = f.tap("c1", "alarm_control_panel.house", ActionDisarm, nil, r.ConfirmToken, "4321"); !r.OK {
		t.Errorf("disarm: %+v", r)
	}
	for _, a := range f.auditLog() {
		if strings.Contains(fmt.Sprintf("%+v", a), "4321") {
			t.Errorf("audit carries the code: %+v", a)
		}
	}
	r = f.tap("c1", "alarm_control_panel.house", ActionArm, map[string]any{"mode": "night"}, "", "")
	if r.Needs != NeedsConfirm || r.Prompt != "Arm “House alarm” (alarm_control_panel.house)?" {
		t.Errorf("arm: %+v", r)
	}
	if r := f.tap("c1", "alarm_control_panel.house", ActionArm, map[string]any{"mode": "vacation"}, "", ""); r.Code != CodeInvalid {
		t.Errorf("arm bad mode: %+v", r)
	}
	if r := f.tap("c1", "alarm_control_panel.house", ActionDisarm, map[string]any{"code": "1"}, "", ""); r.Code != CodeInvalid {
		t.Errorf("disarm with a value: %+v", r)
	}
}

func TestCommanderRateLimits(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{Rate: RateConfig{PerEntityBurst: 2, PerEntityPerMinute: 60, GlobalBurst: 3, GlobalPerMinute: 60}})
	on := func(id string) Result { return f.tap("c", id, ActionTurnOn, nil, "", "") }
	for i := 0; i < 2; i++ {
		if !on("light.kitchen_ceiling").OK {
			t.Fatalf("burst refused at %d", i)
		}
	}
	if r := on("light.kitchen_ceiling"); r.Code != CodeRateLimited {
		t.Errorf("per-entity: %+v", r)
	}
	if !on("switch.desk_lamp").OK {
		t.Error("other entity limited by the first one's bucket")
	}
	if r := on("switch.desk_lamp"); r.Code != CodeRateLimited {
		t.Errorf("global: %+v", r)
	}
	f.clock.Add(time.Second) // one token back in each bucket
	if !on("light.kitchen_ceiling").OK {
		t.Error("no refill")
	}
	if r := on("switch.desk_lamp"); r.Code != CodeRateLimited {
		t.Errorf("global refill too fast: %+v", r)
	}
	// A per-entity refusal does not spend a global token.
	f.clock.Add(time.Minute)
	for i := 0; i < 7; i++ {
		on("light.kitchen_ceiling")
	}
	if !on("switch.desk_lamp").OK {
		t.Error("per-entity refusals drained the global bucket")
	}
}

func TestCommanderRateLimitsConfirmation(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{Rate: RateConfig{PerEntityBurst: 1, PerEntityPerMinute: 1, GlobalBurst: 1, GlobalPerMinute: 1}})
	// Asking for confirmation does not charge the command limits...
	var tok string
	for i := 0; i < issueBurst; i++ {
		r := f.tap("c1", "cover.garage_door", ActionOpen, nil, "", "")
		if r.Needs != NeedsConfirm {
			t.Fatalf("issue %d: %+v", i, r)
		}
		tok = r.ConfirmToken
	}
	// ...but issuing is limited per connection,
	if r := f.tap("c1", "cover.garage_door", ActionOpen, nil, "", ""); r.Code != CodeRateLimited {
		t.Errorf("issue flood: %+v", r)
	}
	// and another connection is not affected.
	if r := f.tap("c2", "cover.garage_door", ActionOpen, nil, "", ""); r.Needs != NeedsConfirm {
		t.Errorf("other connection: %+v", r)
	}
	// Execution is charged once.
	if r := f.tap("c1", "cover.garage_door", ActionOpen, nil, tok, ""); !r.OK {
		t.Fatalf("confirmed: %+v", r)
	}
	f.clock.Add(2 * time.Second)
	r := f.tap("c2", "cover.garage_door", ActionOpen, nil, "", "")
	if r = f.tap("c2", "cover.garage_door", ActionOpen, nil, r.ConfirmToken, ""); r.Code != CodeRateLimited {
		t.Errorf("second execution within the limit: %+v", r)
	}
}

func TestLimiterBoundsBuckets(t *testing.T) {
	l := newLimiter()
	now := newClock().Now()
	for i := 0; i < maxBuckets+50; i++ {
		l.allow(fmt.Sprintf("switch.s%d", i), RateConfig{PerEntityBurst: 5, PerEntityPerMinute: 60}, now)
		now = now.Add(10 * time.Second)
	}
	if len(l.perEntity) > maxBuckets {
		t.Errorf("%d buckets", len(l.perEntity))
	}
}

func TestTokenStoreGlobalCapSparesQuietConnections(t *testing.T) {
	var s tokenStore
	now := newClock().Now()
	quiet, err := s.issue("quiet", "q", NeedsConfirm, now)
	must(t, err)
	for c := 0; c < 40; c++ {
		for i := 0; i < maxConnTokens; i++ {
			_, err := s.issue(fmt.Sprintf("flood%d", c), "x", NeedsConfirm, now)
			must(t, err)
		}
	}
	if s.len() > maxTokens {
		t.Errorf("%d tokens", s.len())
	}
	if !consumed(&s, quiet, "q", now) {
		t.Error("40 flooding connections evicted the quiet connection's token")
	}
}

// consumed is tokenStore.consume's validity alone.
func consumed(s *tokenStore, tok, binding string, now time.Time) bool {
	_, ok := s.consume(tok, binding, now)
	return ok
}

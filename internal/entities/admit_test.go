package entities

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// Request.Admit is asked only for a command about to execute: not for a
// refusal, not for a confirmation that is asked, and a refusal from it
// sends nothing and charges no entity limit.
func TestRequestAdmit(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{})
	asked := 0
	admit := func(err error) func() error {
		return func() error { asked++; return err }
	}
	do := func(id, action string, value map[string]any, token string, a func() error) Result {
		return f.cmd.Do(context.Background(), Request{
			Origin: OriginTap, Conn: "c1", Shown: shownAll, ConfirmToken: NewSecret(token),
			Command: Command{Entity: id, Action: action, Value: value}, Admit: a,
		})
	}
	// A confirm-tier tap that is asked to confirm does not reach Admit.
	r := do("cover.garage_door", ActionOpen, nil, "", admit(nil))
	if r.Needs != NeedsConfirm || asked != 0 {
		t.Fatalf("confirm step asked Admit: %+v asked=%d", r, asked)
	}
	// Refused by Admit: rate_limited, nothing sent.
	r = do("cover.garage_door", ActionOpen, nil, r.ConfirmToken, admit(errors.New("member limit")))
	if r.OK || r.Code != CodeRateLimited || asked != 1 || len(f.src.calls()) != 0 {
		t.Fatalf("Admit refusal: %+v asked=%d calls=%d", r, asked, len(f.src.calls()))
	}
	// A direct tap that Admit allows runs.
	if r = do("light.kitchen_ceiling", ActionTurnOn, nil, "", admit(nil)); !r.OK || asked != 2 || len(f.src.calls()) != 1 {
		t.Fatalf("admitted: %+v asked=%d", r, asked)
	}
	// An unknown entity never reaches Admit.
	if r = do("light.nowhere", ActionTurnOn, nil, "", admit(nil)); r.OK || asked != 2 {
		t.Fatalf("unknown reached Admit: %+v", r)
	}
	last := f.auditLog()
	found := false
	for _, e := range last {
		if e.Result == "principal_rate_limited" {
			found = true
		}
	}
	if !found {
		t.Fatal("Admit refusal not audited")
	}
}

func TestNeverGrantable(t *testing.T) {
	for _, d := range []string{DomainLock, DomainAlarm, DomainScene, DomainScript} {
		if !NeverGrantable(d) {
			t.Errorf("%s grantable", d)
		}
	}
	for _, d := range []string{DomainLight, DomainSwitch, DomainCover, DomainClimate, DomainSensor, "fan"} {
		if NeverGrantable(d) {
			t.Errorf("%s not grantable", d)
		}
	}
}

// An Admit error that is an *Error keeps its code (a grant taken back
// between the shown set and the command is not_shown, not a limit), and
// nothing runs.
func TestRequestAdmitKeepsCode(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{})
	r := f.cmd.Do(context.Background(), Request{
		Origin: OriginTap, Conn: "c1", Shown: shownAll,
		Command: Command{Entity: "light.kitchen_ceiling", Action: ActionTurnOn},
		Admit:   func() error { return &Error{Code: CodeNotShown, Msg: "no longer granted"} },
	})
	if r.OK || r.Code != CodeNotShown || len(f.src.calls()) != 0 {
		t.Fatalf("admit with a code: %+v", r)
	}
}

// Members' commands use their own buckets: a member using up the limits
// of a device never refuses the owner's commands to it, and the reverse.
func TestMemberLimitsAreSeparate(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{Rate: RateConfig{PerEntityBurst: 2, PerEntityPerMinute: 1, GlobalBurst: 3, GlobalPerMinute: 1}})
	do := func(member bool) Result {
		return f.cmd.Do(context.Background(), Request{Origin: OriginTap, Conn: "c", Shown: shownAll, MemberLimits: member,
			Command: Command{Entity: "light.kitchen_ceiling", Action: ActionToggle}})
	}
	for i := 0; i < 2; i++ {
		if r := do(true); !r.OK {
			t.Fatalf("member %d: %+v", i, r)
		}
	}
	if r := do(true); r.Code != CodeRateLimited {
		t.Fatalf("member over the limit: %+v", r)
	}
	for i := 0; i < 2; i++ {
		if r := do(false); !r.OK {
			t.Fatalf("owner refused after a member used the limit: %+v", r)
		}
	}
}

func TestValidAreaID(t *testing.T) {
	for _, s := range []string{"guest_room", "Hall-2", "01HX"} {
		if !ValidAreaID(s) {
			t.Errorf("%q refused", s)
		}
	}
	for _, s := range []string{"", "guest room", "kitchenK", "a/b", strings.Repeat("a", 65)} {
		if ValidAreaID(s) {
			t.Errorf("%q accepted", s)
		}
	}
}

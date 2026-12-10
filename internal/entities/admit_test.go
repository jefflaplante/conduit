package entities

import (
	"context"
	"errors"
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

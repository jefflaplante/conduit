package entities

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// armPanel makes the fake source behave like a panel that needs code
// "4321" to arm (needsCode) or not, and tracks what it saw.
func armPanel(f *cmdFixture, needsCode bool) {
	f.src.mu.Lock()
	f.src.exec = func(code string, c Command) error {
		switch {
		case c.Action != ActionArm && c.Action != ActionDisarm:
			return nil
		case code == "" && (needsCode || c.Action == ActionDisarm):
			return fmt.Errorf("panel: %w", ErrCodeRequired)
		case code != "" && code != "4321":
			return fmt.Errorf("panel rejected %s: %w", code, ErrWrongCode)
		}
		return nil
	}
	f.src.mu.Unlock()
}

var away = map[string]any{"mode": "away"}

const alarmID = "alarm_control_panel.house"

func newArmFixture(t *testing.T, needsCode bool) *cmdFixture {
	f := newCmdFixture(t, ControlConfig{Allow: []string{alarmID}})
	armPanel(f, needsCode)
	return f
}

// confirmArm runs the confirm step and the confirmed arm without a code.
func confirmArm(t *testing.T, f *cmdFixture, value map[string]any) Result {
	t.Helper()
	r := f.tap("c1", alarmID, ActionArm, value, "", "")
	if r.Needs != NeedsConfirm {
		t.Fatalf("first arm: %+v", r)
	}
	return f.tap("c1", alarmID, ActionArm, value, r.ConfirmToken, "")
}

func TestArmWithoutCode(t *testing.T) {
	f := newArmFixture(t, false)
	if r := confirmArm(t, f, away); !r.OK {
		t.Fatalf("arm: %+v", r)
	}
	if calls := f.src.calls(); len(calls) != 1 || f.src.lastCode() != "" {
		t.Fatalf("calls %v code %q", calls, f.src.lastCode())
	}
}

func TestArmAsksForCodeThenExecutesWithIt(t *testing.T) {
	f := newArmFixture(t, true)
	r := confirmArm(t, f, away)
	if r.Needs != NeedsCode || r.Prompt != "Enter the code to arm “House alarm” (alarm_control_panel.house)" ||
		!strings.HasPrefix(r.ConfirmToken, "ct_") {
		t.Fatalf("after code required: %+v", r)
	}
	if a := f.auditLog(); a[len(a)-1].Result != "needs_code" {
		t.Errorf("audit %+v", a[len(a)-1])
	}
	ok := f.tap("c1", alarmID, ActionArm, away, r.ConfirmToken, "4321")
	if !ok.OK || f.src.lastCode() != "4321" || len(f.src.calls()) != 2 {
		t.Fatalf("with code: %+v (code %q, %d calls)", ok, f.src.lastCode(), len(f.src.calls()))
	}
	// The code token is single use.
	if r := f.tap("c1", alarmID, ActionArm, away, r.ConfirmToken, "4321"); r.OK || r.Needs != NeedsConfirm {
		t.Errorf("reused code token: %+v", r)
	}
	for _, a := range f.auditLog() {
		if strings.Contains(fmt.Sprintf("%+v", a), "4321") {
			t.Errorf("audit carries the code: %+v", a)
		}
	}
}

// The code token is bound to the connection, device, action and value of
// the confirmed request; any change starts over without executing.
func TestArmCodeTokenBinding(t *testing.T) {
	for _, tc := range []struct {
		name   string
		conn   string
		action string
		value  map[string]any
	}{
		{"changed value", "c1", ActionArm, map[string]any{"mode": "home"}},
		{"other connection", "c2", ActionArm, away},
		{"other action", "c1", ActionDisarm, nil},
	} {
		f := newArmFixture(t, true)
		r := confirmArm(t, f, away)
		if r.Needs != NeedsCode {
			t.Fatalf("%s: %+v", tc.name, r)
		}
		n := len(f.src.calls())
		got := f.tap(tc.conn, alarmID, tc.action, tc.value, r.ConfirmToken, "4321")
		if got.OK || got.Needs == "" || got.ConfirmToken == r.ConfirmToken || len(f.src.calls()) != n {
			t.Errorf("%s: %+v (%d calls)", tc.name, got, len(f.src.calls()))
		}
	}
	// Expiry: a fresh confirmation is asked for.
	f := newArmFixture(t, true)
	r := confirmArm(t, f, away)
	f.clock.Add(tokenTTL)
	if got := f.tap("c1", alarmID, ActionArm, away, r.ConfirmToken, "4321"); got.OK || got.Needs != NeedsConfirm {
		t.Errorf("expired: %+v", got)
	}
	// A code without any token never executes.
	n := len(f.src.calls())
	if got := f.tap("c1", alarmID, ActionArm, away, "", "4321"); got.Needs != NeedsConfirm || len(f.src.calls()) != n {
		t.Errorf("code without token: %+v", got)
	}
}

func TestArmWrongCodeSharesTheLockout(t *testing.T) {
	f := newArmFixture(t, true)
	armWith := func(code string) Result {
		r := confirmArm(t, f, away)
		if r.Needs != NeedsCode {
			return r
		}
		return f.tap("c1", alarmID, ActionArm, away, r.ConfirmToken, code)
	}
	for i := 0; i < codeFailLimit; i++ {
		r := armWith("1111")
		if r.Code != CodeDenied || strings.Contains(r.Error+r.Internal.Error(), "1111") {
			t.Fatalf("wrong code %d: %+v", i, r)
		}
		if a := f.auditLog(); a[len(a)-1].Result != "wrong_code" {
			t.Fatalf("audit %+v", a[len(a)-1])
		}
		f.clock.Add(time.Minute)
	}
	// Locked out: an arm that needs a code is refused at the code step,
	// and an arm with a code before anything else.
	if r := confirmArm(t, f, away); r.Code != CodeRateLimited || r.Needs != "" {
		t.Fatalf("arm needing a code during lockout: %+v", r)
	}
	if a := f.auditLog(); a[len(a)-1].Result != "code_lockout" {
		t.Errorf("audit %+v", a[len(a)-1])
	}
	// A code without a code-step token is ignored: a fresh confirmation.
	n := len(f.src.calls())
	if r := f.tap("c1", alarmID, ActionArm, away, "", "4321"); r.Needs != NeedsConfirm || len(f.src.calls()) != n {
		t.Errorf("arm with a code and no token during lockout: %+v", r)
	}
	// Disarm is locked out too.
	if r := f.tap("c1", alarmID, ActionDisarm, nil, "", ""); r.Code != CodeRateLimited {
		t.Errorf("disarm during an arm lockout: %+v", r)
	}
	// A panel that arms without a code is never blocked.
	armPanel(f, false)
	if r := confirmArm(t, f, away); !r.OK {
		t.Errorf("plain arm during lockout: %+v", r)
	}
	f.clock.Add(codeLockout)
	armPanel(f, true)
	if r := armWith("4321"); !r.OK {
		t.Errorf("after the lockout: %+v", r)
	}
}

// Wrong disarm codes lock out an arm with a code as well.
func TestDisarmLockoutBlocksArmWithCode(t *testing.T) {
	f := newArmFixture(t, true)
	for i := 0; i < codeFailLimit; i++ {
		r := f.tap("c1", alarmID, ActionDisarm, nil, "", "")
		if r = f.tap("c1", alarmID, ActionDisarm, nil, r.ConfirmToken, "0000"); r.Code != CodeDenied {
			t.Fatalf("disarm %d: %+v", i, r)
		}
	}
	if r := confirmArm(t, f, away); r.Code != CodeRateLimited {
		t.Errorf("arm needing a code after disarm lockout: %+v", r)
	}
}

// A code-required answer to an arm without a user code (HA's default code
// missing) is a wrong code nobody typed: it is not counted.
func TestArmWrongCodeWithoutUserCodeNotCounted(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{Allow: []string{alarmID}})
	f.src.setErr(ErrWrongCode)
	for i := 0; i < 2*codeFailLimit; i++ {
		if r := confirmArm(t, f, away); r.Code != CodeDenied {
			t.Fatalf("arm %d: %+v", i, r)
		}
		f.clock.Add(2 * time.Second) // under the command rate limit, inside the lockout window
	}
	f.src.setErr(nil)
	r := f.tap("c1", alarmID, ActionDisarm, nil, "", "")
	if r = f.tap("c1", alarmID, ActionDisarm, nil, r.ConfirmToken, "4321"); !r.OK {
		t.Errorf("disarm locked out by codes nobody typed: %+v", r)
	}
}

func TestArmCodeFailureTextIsFixed(t *testing.T) {
	f := newArmFixture(t, true)
	r := confirmArm(t, f, away)
	f.src.mu.Lock()
	f.src.exec = func(code string, _ Command) error {
		return &Error{Code: CodeUnavailable, Msg: "panel offline, last code " + code}
	}
	f.src.mu.Unlock()
	got := f.tap("c1", alarmID, ActionArm, away, r.ConfirmToken, "4321")
	if got.Code != CodeUnavailable || got.Internal.Error() != "arm: the source reported unavailable" {
		t.Errorf("%+v", got)
	}
}

// ErrCodeRequired from any action but arm is invalid; the agent can never
// supply a code and is told to have the user arm it.
func TestCodeRequiredElsewhereAndFromTheAgent(t *testing.T) {
	f := newArmFixture(t, true)
	f.src.mu.Lock()
	f.src.exec = func(string, Command) error { return ErrCodeRequired }
	f.src.mu.Unlock()
	if r := f.tap("c1", "switch.desk_lamp", ActionTurnOn, nil, "", ""); r.Code != CodeInvalid || r.Needs != "" {
		t.Errorf("turn_on: %+v", r)
	}
	r := f.agent(alarmID, ActionArm, away, "4321")
	if r.Code != CodeDenied || r.Needs != "" || !strings.Contains(r.Error, "ask the user to arm it from the app") {
		t.Errorf("agent arm: %+v", r)
	}
	if f.src.lastCode() != "" {
		t.Error("the agent's code reached the source")
	}
	if r := f.agent(alarmID, ActionDisarm, nil, "4321"); r.Code != CodeDenied {
		t.Errorf("agent disarm: %+v", r)
	}
}

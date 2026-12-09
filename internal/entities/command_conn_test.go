package entities

import (
	"context"
	"testing"
)

// ForgetConn drops every token of the connection and no other's.
func TestCommanderForgetConn(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{})
	a := f.tap("c1", "cover.garage_door", ActionOpen, nil, "", "")
	b := f.tap("c2", "cover.garage_door", ActionOpen, nil, "", "")
	if a.ConfirmToken == "" || b.ConfirmToken == "" {
		t.Fatalf("no tokens: %+v %+v", a, b)
	}
	f.cmd.ForgetConn("c1")
	if n := f.cmd.tokens.len(); n != 1 {
		t.Fatalf("%d tokens left, want 1", n)
	}
	if r := f.tap("c1", "cover.garage_door", ActionOpen, nil, a.ConfirmToken, ""); r.OK || r.Needs != NeedsConfirm {
		t.Fatalf("forgotten token accepted: %+v", r)
	}
	if r := f.tap("c2", "cover.garage_door", ActionOpen, nil, b.ConfirmToken, ""); !r.OK {
		t.Fatalf("other connection's token refused: %+v", r)
	}
	f.cmd.ForgetConn("nobody") // no-op
}

// The audit event names the connection (taps) so the caller can say which
// client acted.
func TestAuditEventCarriesConn(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{})
	f.tap("conn_7", "switch.desk_lamp", ActionTurnOn, nil, "", "")
	f.agent("switch.desk_lamp", ActionTurnOff, nil, "")
	log := f.auditLog()
	if len(log) != 2 || log[0].Conn != "conn_7" || log[1].Conn != "" {
		t.Fatalf("audit = %+v", log)
	}
}

// A Publisher that returns an *Error picks the result code (a broker that
// is not connected is unavailable, not failed).
func TestZ2MExecuteKeepsPublisherCode(t *testing.T) {
	reg, z, pub, _ := newZ2MFixture(t, nil)
	e := mustGet(t, reg, "switch.desk_lamp")
	pub.err = &Error{Code: CodeUnavailable, Msg: "broker not connected"}
	if err := z.Execute(context.Background(), e, Command{Entity: e.ID, Action: ActionTurnOn}); CodeOf(err) != CodeUnavailable {
		t.Fatalf("err = %v (code %s), want unavailable", err, CodeOf(err))
	}
}

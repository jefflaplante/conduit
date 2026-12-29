package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/protocol"
)

func memberPhone(t *testing.T, gw *Gateway, member, token string, kinds map[string]bool) *Client {
	t.Helper()
	c := newMemberWSClient("phone_"+member, member)
	c.TokenID = "tok_" + member
	addClient(gw, c)
	gw.handleClientHello(c, &protocol.ClientHello{Client: "aegis", Capabilities: []string{protocol.CapabilityPushV1, protocol.CapabilityFocusV1}})
	drainFrames(t, c)
	if !c.PushCapable() {
		t.Fatalf("push not offered to %s", member)
	}
	f := registerFrame(token)
	f.Kinds = kinds
	gw.handlePushRegister(context.Background(), c, f)
	if r := nextOfType(t, c, "push_result"); r["ok"] != true {
		t.Fatalf("register: %v", r)
	}
	return c
}

// Each member's phone hears of their own things and of nobody else's.
func TestPushMembersOwnDevicesOnly(t *testing.T) {
	gw, f := focusGateway(t)
	root := enableTestMembers(t, gw, "m_ana", "m_bob")
	ana, bob := mustMember(t, "m_ana"), mustMember(t, "m_bob")
	anaPhone, bobPhone, ownerPhone := strings.Repeat("aa", 32), strings.Repeat("bb", 32), testPushToken
	phone := memberPhone(t, gw, "m_ana", anaPhone, map[string]bool{"reminder": true})
	memberPhone(t, gw, "m_bob", bobPhone, nil)
	o := pushClient(t, gw, "o", protocol.CapabilityPushV1)
	gw.handlePushRegister(context.Background(), o, registerFrame(ownerPhone))
	nextOfType(t, o, "push_result")

	only := func(token, kind string) {
		t.Helper()
		req := f.next(t)
		if req.Token != token || !strings.Contains(string(req.Payload), `"k":"`+kind+`"`) {
			t.Fatalf("sent %s to %s…, want %s to %s…", req.Payload, req.Token[:4], kind, token[:4])
		}
		f.none(t)
	}
	gw.pushTurnFinished(ana, "ws_ana", true, time.Now(), false)
	only(anaPhone, "question")
	gw.pushTurnFinished(principal.Owner, "ws_o", true, time.Now(), false)
	only(ownerPhone, "question")
	gw.pushRelay(bob)
	only(bobPhone, "relay")

	// A reminder comes whoever looks; an app without words for one is
	// told of a note.
	gw.handlePushPresence(phone, &protocol.PushPresence{State: protocol.PushActive})
	if !gw.pushReminder(ana, "ws_ana", "1", false) || !gw.pushReminder(bob, "ws_bob", "1", false) {
		t.Fatal("no device was found")
	}
	got := map[string]string{}
	for i := 0; i < 2; i++ {
		req := f.next(t)
		got[req.Token] = string(req.Payload)
	}
	if !strings.Contains(got[anaPhone], "PUSH_REMINDER_TITLE") || !strings.Contains(got[bobPhone], "PUSH_NOTIFY_TITLE") {
		t.Fatalf("reminders %v", got)
	}

	// Their timers are apart, and a disabled member's phone stays quiet.
	gw.handleFocusUpdate(context.Background(), phone, focusUpdate("0000", 0, focusReady()))
	if r := nextOfType(t, phone, "focus_result"); r["ok"] != true {
		t.Fatalf("focus: %v", r)
	}
	if row, err := gw.focus.store.Get(context.Background(), "owner"); err != nil || row.Rev != 0 {
		t.Fatalf("the owner's timer: %+v %v", row, err)
	}
	setMemberDisabled(t, root, "m_ana")
	gw.pushTurnFinished(ana, "ws_ana", true, time.Now(), false)
	if gw.pushReminder(ana, "ws_ana", "2", false) {
		t.Fatal("a disabled member was told")
	}
	f.none(t)
}

func TestPushNotForGuests(t *testing.T) {
	gw, _ := focusGateway(t)
	root := enableTestMembers(t, gw)
	reg, err := members.Load(members.Path(root))
	if err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(time.Hour)
	if _, err := reg.Add("m_ana", "Guest", members.KindGuest, time.Now(), &until); err != nil {
		t.Fatal(err)
	}
	if err := members.Save(members.Path(root), reg); err != nil {
		t.Fatal(err)
	}
	c := newMemberWSClient("g", "m_ana")
	addClient(gw, c)
	if gw.pushOffered(c) || gw.focusOffered(c) {
		t.Fatal("offered to a guest")
	}
}

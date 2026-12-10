package gateway

import (
	"context"
	"testing"

	"conduit/internal/approval"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/tools/types"
)

// Multi-user design, phase 0: the owner gates that used "a live human
// started this turn" as the owner test now need the owner principal too.

func liveCtx(p *principal.Principal) context.Context {
	ctx := types.WithRequestContext(context.Background(), "telegram", "103", "telegram_103")
	ctx = approval.WithInteractiveOrigin(ctx, approval.Origin{Source: "telegram", ChannelID: "telegram", UserID: "103"})
	if p != nil {
		ctx = principal.With(ctx, *p)
	}
	return ctx
}

func TestIsOwnerTurn_NeedsOwnerPrincipalAndLiveTurn(t *testing.T) {
	member, _ := principal.Member("m_rex")
	owner, system := principal.Owner, principal.System
	cases := []struct {
		name string
		ctx  context.Context
		want bool
	}{
		{"live owner", liveCtx(&owner), true},
		{"live member", liveCtx(&member), false},
		{"live, no principal", liveCtx(nil), false},
		{"live system", liveCtx(&system), false},
		{"owner, not live (cron)", principal.With(approval.WithNonInteractive(context.Background(), "cron"), owner), false},
		{"owner, no origin", principal.With(context.Background(), owner), false},
		{"nothing", context.Background(), false},
	}
	for _, c := range cases {
		if got := isOwnerTurn(c.ctx); got != c.want {
			t.Errorf("%s: isOwnerTurn = %v, want %v", c.name, got, c.want)
		}
		if got := toolTopicScope(c.ctx).owner; got != c.want {
			t.Errorf("%s: toolTopicScope owner = %v, want %v", c.name, got, c.want)
		}
	}
}

// A member's live turn reaches only what any other chat could: its own
// session and its own chat's sessions, not every session.
func TestCanAccessSession_MemberIsNotOwner(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	other := mustSession(t, store, "telegram_owner_chat", "42", "telegram")
	own := mustSession(t, store, "telegram_103", "103", "telegram")
	member, _ := principal.Member("m_rex")
	owner := principal.Owner

	if gw.CanAccessSession(liveCtx(&member), other.Key) {
		t.Error("a member's live turn reached another chat's session")
	}
	if gw.CanAccessSession(liveCtx(nil), other.Key) {
		t.Error("a live turn without a principal reached another chat's session")
	}
	if !gw.CanAccessSession(liveCtx(&member), own.Key) {
		t.Error("a member's live turn lost its own session")
	}
	if !gw.CanAccessSession(liveCtx(&owner), other.Key) {
		t.Error("the owner's live turn lost access to other sessions")
	}
}

// Channel-ingress /topic gets owner scope only for the owner principal's
// chat: a member chat cannot enter the owner's topic.
func TestChannelTopicCommand_MemberChatIsNotOwner(t *testing.T) {
	gw, _ := newTopicTestGateway(t)
	seedOwnerTopic(t, gw, false)

	gw.handleIncomingMessage(context.Background(), &protocol.IncomingMessage{
		ChannelID: "telegram", UserID: "103", Text: "/topic work", Principal: "m_rex",
	})
	if ptr, err := gw.topicStore().Pointer(topicChatKey("telegram", "103")); err != nil || ptr == "work" {
		t.Fatalf("member chat pointer = %q, %v; must not enter the owner's topic", ptr, err)
	}

	// The owner's chat (an adapter without a principal model, or a legacy
	// pairing) keeps owner scope.
	gw.handleIncomingMessage(context.Background(), &protocol.IncomingMessage{
		ChannelID: "telegram", UserID: "101", Text: "/topic work",
	})
	if ptr, err := gw.topicStore().Pointer(topicChatKey("telegram", "101")); err != nil || ptr != "work" {
		t.Fatalf("owner chat pointer = %q, %v; want work", ptr, err)
	}
}

func TestChannelPrincipal(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"", "owner", true},
		{"owner", "owner", true},
		{"m_rex", "m_rex", true},
		{"system", "", false},
		{"Owner", "", false},
		{"m_", "", false},
		{"bogus", "", false},
	}
	for _, c := range cases {
		got, err := channelPrincipal(&protocol.IncomingMessage{Principal: c.in})
		if c.ok != (err == nil) || (c.ok && got.ID != c.want) {
			t.Errorf("%q: %+v, %v", c.in, got, err)
		}
		if !c.ok && got.IsOwner() {
			t.Errorf("%q: refused value resolved to the owner", c.in)
		}
	}
}

func TestClientTurnPrincipal(t *testing.T) {
	if p := newTestWSClient("o").TurnPrincipal(); !p.IsOwner() {
		t.Errorf("owner client = %+v", p)
	}
	if p := newAutomationWSClient("a").TurnPrincipal(); p != principal.System {
		t.Errorf("automation client = %+v", p)
	}
	if p := (&Client{}).TurnPrincipal(); p.IsOwner() {
		t.Error("a zero client is the owner")
	}
}

// A message from another principal is never folded into a running turn,
// even with the same steering scope.
func TestSteer_OfferRequiresSamePrincipal(t *testing.T) {
	r := &TurnRunner{steer: map[string]*steerBox{}}
	origin := &approval.Origin{}
	member, _ := principal.Member("m_rex")
	r.openSteerLocked("k", TurnRequest{SteerScope: "ws:c1", Origin: origin, Text: "a", Principal: principal.Owner})
	if e := r.offerSteerLocked("k", TurnRequest{SteerScope: "ws:c1", Origin: origin, Text: "b", Principal: member}); e != nil {
		t.Fatal("a member's message was offered to the owner's running turn")
	}

	r2 := &TurnRunner{steer: map[string]*steerBox{}}
	r2.openSteerLocked("k", TurnRequest{SteerScope: "ws:c1", Origin: origin, Text: "a", Principal: principal.Owner})
	if e := r2.offerSteerLocked("k", TurnRequest{SteerScope: "ws:c1", Origin: origin, Text: "b", Principal: principal.Owner}); e == nil {
		t.Fatal("the same principal's message was not offered")
	}
}

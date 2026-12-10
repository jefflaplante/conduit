package gateway

import (
	"context"
	"sync"
	"testing"
	"time"

	"conduit/internal/ai"
	"conduit/internal/approval"
	"conduit/internal/config"
	"conduit/internal/middleware"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/scheduler"
	"conduit/internal/sessions"
	"conduit/internal/tools/types"
)

// Multi-user design, phase 0: every turn entry point resolves its principal
// at ingress, records it on the session, and a turn without one is never
// the owner.

// principalSeen is what one provider call saw on its context.
type principalSeen struct {
	p         principal.Principal
	carried   bool // principal.From's ok
	ownerTurn bool // isOwnerTurn
	source    string
	session   string
}

// principalProvider records the principal of every turn that reaches it.
type principalProvider struct {
	mu   sync.Mutex
	seen []principalSeen
}

func (p *principalProvider) Name() string { return "principal" }

func (p *principalProvider) GenerateResponse(ctx context.Context, _ *ai.GenerateRequest) (*ai.GenerateResponse, error) {
	pr, ok := principal.From(ctx)
	o, _ := approval.OriginFrom(ctx)
	p.mu.Lock()
	p.seen = append(p.seen, principalSeen{p: pr, carried: ok, ownerTurn: isOwnerTurn(ctx), source: o.Source, session: types.RequestSessionKey(ctx)})
	p.mu.Unlock()
	return &ai.GenerateResponse{Content: "ok", FinishReason: "stop"}, nil
}

func (p *principalProvider) calls() []principalSeen {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]principalSeen(nil), p.seen...)
}

func (p *principalProvider) last(t *testing.T) principalSeen {
	t.Helper()
	c := p.calls()
	if len(c) == 0 {
		t.Fatal("no turn reached the provider")
	}
	return c[len(c)-1]
}

func newPrincipalGateway(t *testing.T) (*Gateway, *sessions.Store, *principalProvider) {
	t.Helper()
	gw, store, router := newTestGatewayWithRouter(t)
	gw.setLifecycleCtx(context.Background())
	p := &principalProvider{}
	router.RegisterProvider("testprov", p)
	return gw, store, p
}

func recordedPrincipal(t *testing.T, store *sessions.Store, key string) string {
	t.Helper()
	s, err := store.GetSession(key)
	if err != nil {
		t.Fatal(err)
	}
	return s.Context[sessions.ContextPrincipal]
}

func TestPrincipalIngress_Channel(t *testing.T) {
	gw, store, p := newPrincipalGateway(t)
	enableTestMembers(t, gw, "m_rex") // phase 1: a member must be registered to act
	cases := []struct {
		user, adapterPrincipal string
		want                   principal.Principal
		ownerTurn              bool
	}{
		{"101", "", principal.Owner, true},      // adapter without a principal model: owner, as before
		{"102", "owner", principal.Owner, true}, // approved legacy pairing
		{"103", "m_rex", principal.Principal{ID: "m_rex", Kind: principal.KindMember}, false},
	}
	for _, c := range cases {
		gw.handleIncomingMessage(context.Background(), &protocol.IncomingMessage{
			ChannelID: "telegram", UserID: c.user, Text: "hello", Principal: c.adapterPrincipal,
		})
		got := p.last(t)
		if got.p != c.want || !got.carried || got.ownerTurn != c.ownerTurn {
			t.Errorf("user %s (%q): turn saw %+v", c.user, c.adapterPrincipal, got)
		}
		sess, err := store.GetLatestSession(c.user, "telegram")
		if err != nil {
			t.Fatal(err)
		}
		if rec := sess.Context[sessions.ContextPrincipal]; rec != c.want.ID {
			t.Errorf("user %s: session recorded %q, want %q", c.user, rec, c.want.ID)
		}
	}
}

func TestPrincipalIngress_ChannelInvalidIsDropped(t *testing.T) {
	gw, store, p := newPrincipalGateway(t)
	for i, bad := range []string{"system", "Owner", "m_", "rex"} {
		user := []string{"201", "202", "203", "204"}[i]
		gw.handleIncomingMessage(context.Background(), &protocol.IncomingMessage{
			ChannelID: "telegram", UserID: user, Text: "hello", Principal: bad,
		})
		if _, err := store.GetLatestSession(user, "telegram"); err == nil {
			t.Errorf("%q: a session was created for a dropped message", bad)
		}
	}
	if n := len(p.calls()); n != 0 {
		t.Fatalf("%d turns ran for messages with an invalid principal", n)
	}
}

func TestPrincipalIngress_WebSocket(t *testing.T) {
	gw, _, p := newPrincipalGateway(t)

	owner := newTestWSClient("owner-conn")
	gw.handleWebSocketChat(context.Background(), owner, &protocol.ChatMessage{Text: "hello"})
	if got := p.last(t); got.p != principal.Owner || !got.ownerTurn {
		t.Errorf("owner token turn = %+v", got)
	}

	bot := newAutomationWSClient("bot-conn")
	gw.handleWebSocketChat(context.Background(), bot, &protocol.ChatMessage{Text: "hello", UserID: "bot"})
	if got := p.last(t); got.p != principal.System || got.ownerTurn {
		t.Errorf("automation token turn = %+v", got)
	}
}

func TestPrincipalIngress_ScheduledJobIsOwnerButNotALiveTurn(t *testing.T) {
	gw, _, p := newPrincipalGateway(t)
	// Even a context that carried another principal and an interactive
	// origin: the job is the owner's, and nobody is in the turn.
	member, _ := principal.Member("m_rex")
	ctx := principal.With(approval.WithInteractiveOrigin(context.Background(), approval.Origin{Source: "telegram"}), member)
	_ = gw.executeScheduledJob(ctx, &scheduler.Job{ID: "j1", Command: "do the thing"})
	got := p.last(t)
	if got.p != principal.Owner || got.ownerTurn || got.source != "cron" {
		t.Fatalf("cron turn = %+v; want owner principal, not an owner live turn", got)
	}
}

func TestPrincipalIngress_HeartbeatIsOwner(t *testing.T) {
	gw, store, p := newPrincipalGateway(t)
	sess, err := store.GetOrCreateSessionByKey("heartbeat_main", "heartbeat", "heartbeat")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newTurnAIExecutor(gw).ExecutePrompt(context.Background(), sess, "check things", ""); err != nil {
		t.Fatal(err)
	}
	if got := p.last(t); got.p != principal.Owner || got.ownerTurn {
		t.Fatalf("heartbeat turn = %+v", got)
	}
	if rec := recordedPrincipal(t, store, sess.Key); rec != "owner" {
		t.Fatalf("heartbeat session recorded %q", rec)
	}
}

func TestPrincipalIngress_HTTPTest(t *testing.T) {
	if !httpPrincipal(nil).IsOwner() {
		t.Error("a request on an auth-skipped path is no longer the owner")
	}
	// Token metadata decides, as for WS.
	for role, want := range map[string]principal.Principal{"owner": principal.Owner, "automation": principal.System} {
		if got := httpPrincipal(authInfoWithRole(role)); got != want {
			t.Errorf("role %s -> %+v", role, got)
		}
	}
}

func TestPrincipalIngress_DirectClientIsOwner(t *testing.T) {
	c, store := newTestDirectClient(t)
	p := &principalProvider{}
	router, err := ai.NewRouter(config.AIConfig{DefaultProvider: "mock"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	router.RegisterProvider("mock", p)
	c.turns = NewTurnRunner(store, router, nil, nil, activeTurnRegistry{}, nil, nil)
	sess, _ := store.GetOrCreateSession("u1", "tui_u1")
	c.streamChatWithID(sess, "hello", "r1")
	if got := p.last(t); got.p != principal.Owner || !got.ownerTurn {
		t.Fatalf("TUI turn = %+v", got)
	}
}

// A wake has no ingress: it takes the session's recorded principal, and a
// session with none is the system's.
func TestPrincipalIngress_WakeUsesSessionPrincipal(t *testing.T) {
	gw, store, p := newPrincipalGateway(t)
	enableTestMembers(t, gw, "m_rex") // phase 1: a member must be registered to act

	member, _ := store.GetOrCreateSessionByKey("telegram_member", "103", "telegram")
	if _, err := store.StampSessionPrincipal(member.Key, "m_rex"); err != nil {
		t.Fatal(err)
	}
	gw.turns().Run(context.Background(), TurnRequest{Session: member, Text: "wake", NonInteractiveSource: "wake:inter_session"}, discardTurnSink{})
	if got := p.last(t); got.p.ID != "m_rex" || got.ownerTurn {
		t.Errorf("wake of a member session = %+v", got)
	}

	// A restart resume restores the interactive origin; the session's
	// principal still decides whether that is the owner.
	gw.turns().Run(context.Background(), TurnRequest{Session: member, Text: "resume",
		Origin: &approval.Origin{Source: types.WakeSourceRestartResume}}, discardTurnSink{})
	if got := p.last(t); got.p.ID != "m_rex" || got.ownerTurn {
		t.Errorf("interactive resume of a member session = %+v", got)
	}

	bare, _ := store.GetOrCreateSessionByKey("telegram_bare", "104", "telegram")
	gw.turns().Run(context.Background(), TurnRequest{Session: bare, Text: "resume",
		Origin: &approval.Origin{Source: types.WakeSourceRestartResume}}, discardTurnSink{})
	if got := p.last(t); got.p != principal.System || got.ownerTurn {
		t.Errorf("interactive turn on a session with no principal = %+v; want system", got)
	}
	if _, ok := mustContext(t, store, bare.Key)[sessions.ContextPrincipal]; ok {
		t.Error("a turn without a principal recorded one")
	}

	owner, _ := store.GetOrCreateSessionByKey("telegram_owner", "101", "telegram")
	if _, err := store.StampSessionPrincipal(owner.Key, "owner"); err != nil {
		t.Fatal(err)
	}
	gw.turns().Run(context.Background(), TurnRequest{Session: owner, Text: "resume",
		Origin: &approval.Origin{Source: types.WakeSourceRestartResume}}, discardTurnSink{})
	if got := p.last(t); got.p != principal.Owner || !got.ownerTurn {
		t.Errorf("interactive resume of an owner session = %+v", got)
	}
}

// An ingress principal is the turn's but never rewrites the session's.
func TestPrincipalIngress_DoesNotOverwriteSessionPrincipal(t *testing.T) {
	gw, store, p := newPrincipalGateway(t)
	sess, _ := store.GetOrCreateSessionByKey("ws_bot_x", "bot", "ws")
	if _, err := store.StampSessionPrincipal(sess.Key, "system"); err != nil {
		t.Fatal(err)
	}
	gw.turns().Run(context.Background(), TurnRequest{Session: sess, Text: "hi", Principal: principal.Owner,
		Origin: &approval.Origin{Source: "websocket"}}, discardTurnSink{})
	if got := p.last(t); got.p != principal.Owner {
		t.Errorf("owner turn in another principal's session = %+v", got)
	}
	if rec := recordedPrincipal(t, store, sess.Key); rec != "system" {
		t.Errorf("session principal rewritten to %q", rec)
	}
	// An invalid ingress principal runs as the system.
	gw.turns().Run(context.Background(), TurnRequest{Session: sess, Text: "hi", Principal: principal.Principal{ID: "owner", Kind: principal.KindMember},
		Origin: &approval.Origin{Source: "websocket"}}, discardTurnSink{})
	if got := p.last(t); got.p != principal.System || got.ownerTurn {
		t.Errorf("invalid ingress principal = %+v", got)
	}
}

func TestPrincipalIngress_SubAgentInheritsParent(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	gw.setLifecycleCtx(context.Background())
	router, err := ai.NewRouter(config.AIConfig{DefaultProvider: "mock"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := &principalProvider{}
	router.RegisterProvider("mock", p)
	gw.ai = router
	member, _ := principal.Member("m_rex")
	for _, c := range []struct {
		name string
		ctx  context.Context
		want principal.Principal
	}{
		{"member parent", principal.With(context.Background(), member), member},
		{"owner parent", principal.With(context.Background(), principal.Owner), principal.Owner},
		{"no principal", context.Background(), principal.System},
	} {
		done := make(chan struct{})
		key, err := gw.spawnSubAgent(c.ctx, "task", "", "", "", 30, "", "", false, nil, func() { close(done) })
		if err != nil {
			t.Fatalf("%s: spawn: %v", c.name, err)
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: sub-agent did not finish", c.name)
		}
		var got *principalSeen
		for _, s := range p.calls() {
			if s.session == key {
				got = &s
			}
		}
		// Phase 1: a member's sub-agent carries the member's principal and
		// is refused like any member turn of an unregistered member (and
		// members have no SessionsSpawn); its session still records it.
		if c.want.IsMember() {
			if got != nil {
				t.Errorf("%s: an unregistered member's sub-agent reached the model: %+v", c.name, got)
			}
		} else if got == nil || got.p != c.want || got.ownerTurn {
			t.Errorf("%s: sub-agent turn = %+v, want %v (never an owner live turn)", c.name, got, c.want)
		}
		if rec := recordedPrincipal(t, store, key); rec != c.want.ID {
			t.Errorf("%s: sub-agent session recorded %q", c.name, rec)
		}
	}
}

func authInfoWithRole(role string) *middleware.AuthInfo {
	return &middleware.AuthInfo{ClientName: "c", Metadata: map[string]string{"role": role}}
}

func mustContext(t *testing.T, store *sessions.Store, key string) map[string]string {
	t.Helper()
	s, err := store.GetSession(key)
	if err != nil {
		t.Fatal(err)
	}
	return s.Context
}

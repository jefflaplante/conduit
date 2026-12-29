package gateway

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"conduit/internal/agent"
	"conduit/internal/ai"
	"conduit/internal/config"
	"conduit/internal/members"
	"conduit/internal/principal"
)

// routeProvider records the model of every request and the system prompt.
type routeProvider struct {
	name string
	mu   sync.Mutex
	got  []string
	sys  string
	err  error
	mute bool // answers with nothing
}

func (p *routeProvider) Name() string { return p.name }
func (p *routeProvider) GenerateResponse(_ context.Context, req *ai.GenerateRequest) (*ai.GenerateResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.got = append(p.got, req.Model)
	for _, m := range req.Messages {
		if m.Role == "system" {
			p.sys = m.Content
		}
	}
	if p.err != nil {
		return nil, p.err
	}
	if p.mute {
		return &ai.GenerateResponse{FinishReason: "stop"}, nil
	}
	return &ai.GenerateResponse{Content: "ok", FinishReason: "stop", Usage: ai.Usage{PromptTokens: 100_000}}, nil
}
func (p *routeProvider) models() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.got...)
}

type modelGateway struct {
	*Gateway
	root               string
	local, cloud, anth *routeProvider
	say                func(id, text string) *TurnResult
}

// newMemberModelGateway has the default testprov/llama3 ($1 per million
// tokens), cloud (OpenAI type) with small ($10) and an unpriced model, and
// an Anthropic one. Every provider falls back to testprov's model.
func newMemberModelGateway(t *testing.T) *modelGateway {
	t.Helper()
	gw, store, _ := newTurnTestGateway(t)
	off := false
	cfg := config.AIConfig{
		DefaultProvider: "testprov",
		Providers: []config.ProviderConfig{
			{Name: "testprov", Type: "ollama", Model: "llama3", ContextWindow: 8000, FallbackModel: "cloud/small"},
			{Name: "cloud", Type: "openai", APIKey: "x", Model: "small", ContextWindow: 8000, FallbackModel: "testprov/llama3"},
			{Name: "anth", Type: "anthropic", APIKey: "x", Model: "claude-haiku-4-5", FallbackModel: "testprov/llama3"},
			{Name: "tools", Type: "openai", APIKey: "x", Model: "small", Routable: &off},
		},
	}
	agentSys := agent.NewConduitAgentWithIntegration(agent.AgentConfig{Name: "Test"}, nil, nil, nil, nil, nil, nil)
	router, err := ai.NewRouter(cfg, agentSys)
	if err != nil {
		t.Fatal(err)
	}
	g := &modelGateway{Gateway: gw, local: &routeProvider{name: "testprov"}, cloud: &routeProvider{name: "cloud"}, anth: &routeProvider{name: "anth"}}
	for _, p := range []*routeProvider{g.local, g.cloud, g.anth} {
		router.RegisterProvider(p.name, p)
	}
	router.SetSessionStore(store)
	gw.ai, gw.config.AI = router, cfg
	g.root = enableTestMembers(t, gw, "m_ana")
	router.SetPricingResolver(ai.NewPricingResolver(map[string]config.PricingOverride{
		"llama3": {InputPerMToken: 1, OutputPerMToken: 1},
		"small":  {InputPerMToken: 10, OutputPerMToken: 10},
	}))
	n := 0
	g.say = func(id, text string) *TurnResult {
		key := "ws_" + id
		if n++; n == 1 {
			mustSession(t, store, key, "principal:"+id, "websocket")
		}
		return runMemberTurn(gw, id, text, mustContextSession(t, store, key)).wait(t)
	}
	return g
}

func TestMemberModel_UsedForEverything(t *testing.T) {
	g := newMemberModelGateway(t)
	setTestMemberLimits(t, g.root, "m_ana", members.Limits{Model: "cloud/small"})
	if res := g.say("m_ana", "hi"); res.Err != nil {
		t.Fatal(res.Err)
	}
	if got := g.cloud.models(); len(got) != 1 || got[0] != "cloud/small" || len(g.local.models()) != 0 {
		t.Fatalf("cloud asked for %v, default provider for %v", got, g.local.models())
	}
	if !strings.Contains(g.cloud.sys, "model=cloud/small") {
		t.Fatalf("runtime line does not name the model:\n%s", g.cloud.sys)
	}
	// Priced as the model that answered: 100k tokens at $10 a million.
	if got := memberDaySpend(t, g.Gateway, "m_ana"); !near(got, 1) {
		t.Fatalf("charged $%v, want $1", got)
	}
	for _, e := range auditEvents(t, g.root, "m_ana") {
		if (e.Event == members.EventTurnStart || e.Event == members.EventTurnEnd) && e.Model != "cloud/small" {
			t.Fatalf("audit %s names %q", e.Event, e.Model)
		}
	}
	// Never written to the session, so clearing it is enough to go back.
	s := mustContextSession(t, g.sessions, "ws_m_ana")
	if s.Context["model"] != "" || s.Context["provider"] != "" {
		t.Fatalf("the member's model was stored on the session: %v", s.Context)
	}
	ana, _ := principal.Member("m_ana")
	if info := g.sessionInfoFor(ana, s); info.Model != "cloud/small" || !info.ModelIsDefault {
		t.Fatalf("session_info model %q default %v", info.Model, info.ModelIsDefault)
	}
	if s := g.sessionAsRun(s); s.Context["model"] != "cloud/small" {
		t.Fatalf("sessionAsRun = %v", s.Context)
	}
	setTestMemberLimits(t, g.root, "m_ana", members.Limits{DailyUSD: 50})
	if res := g.say("m_ana", "again"); res.Err != nil {
		t.Fatal(res.Err)
	}
	if got := g.local.models(); len(got) != 1 {
		t.Fatalf("after the reset the default provider was asked for %v", got)
	}
}

// The Anthropic provider sends the model name as it is given.
func TestMemberModel_AnthropicGetsTheBareName(t *testing.T) {
	g := newMemberModelGateway(t)
	setTestMemberLimits(t, g.root, "m_ana", members.Limits{Model: "anth/claude-haiku-4-5", Models: []string{"haiku"}})
	if res := g.say("m_ana", "hi"); res.Err != nil {
		t.Fatal(res.Err)
	}
	if got := g.anth.models(); len(got) != 1 || got[0] != "claude-haiku-4-5" {
		t.Fatalf("asked for %v", got)
	}
	if got := memberDaySpend(t, g.Gateway, "m_ana"); got <= 0 {
		t.Fatalf("charged $%v", got)
	}
}

// A model that cannot be used refuses the turn; nothing else answers.
func TestMemberModel_UnusableIsRefused(t *testing.T) {
	for name, lim := range map[string]members.Limits{
		"form":       {Model: "small"},
		"provider":   {Model: "nowhere/small"},
		"price":      {Model: "cloud/mystery-model"},
		"routable":   {Model: "tools/small"},
		"not listed": {Model: "cloud/small", Models: []string{"llama3"}},
	} {
		t.Run(name, func(t *testing.T) {
			g := newMemberModelGateway(t)
			setTestMemberLimits(t, g.root, "m_ana", lim)
			res := g.say("m_ana", "hi")
			if res.Err == nil {
				t.Fatal("the turn ran")
			}
			if n := len(g.local.models()) + len(g.cloud.models()) + len(g.anth.models()); n != 0 {
				t.Fatalf("%d provider calls", n)
			}
			if name != "not listed" && !strings.Contains(res.Err.Error(), "ask whoever runs this assistant") {
				t.Fatalf("refusal = %v", res.Err)
			}
			if !hasEvent(auditEvents(t, g.root, "m_ana"), members.EventTurnRefused) {
				t.Fatal("not audited")
			}
		})
	}
}

// A failing provider does not move a member to another model, unless they
// have none of their own and their list allows the fallback.
func TestMemberModel_Fallback(t *testing.T) {
	g := newMemberModelGateway(t)
	g.cloud.err = errors.New("400 quota exceeded")
	setTestMemberLimits(t, g.root, "m_ana", members.Limits{Model: "cloud/small"})
	if res := g.say("m_ana", "hi"); res.Err == nil || len(g.local.models()) != 0 {
		t.Fatalf("own model: err %v, fallback asked %v", res.Err, g.local.models())
	}
	for _, tc := range []struct {
		lim  members.Limits
		want bool
	}{
		{members.Limits{Model: "cloud/small"}, false},
		{members.Limits{Model: "cloud/small", Models: []string{"small", "llama3"}}, false},
		{members.Limits{Models: []string{"llama3"}}, false},
		{members.Limits{Models: []string{"small"}}, true},
		{members.Limits{}, true},
	} {
		if got := memberFallbackGate(g.ai, tc.lim, func() bool { return true })("cloud/small"); got != tc.want {
			t.Errorf("fallback for %+v = %v", tc.lim, got)
		}
	}
}

func TestMemberModel_Memo(t *testing.T) {
	g := newMemberModelGateway(t)
	if p, m := g.memoRoute(""); p != "testprov" || m != "llama3" {
		t.Fatalf("default memo route = %s %s", p, m)
	}
	if p, _ := g.memoRoute("cloud/small"); p != "cloud" {
		t.Fatalf("member's memo route = %s", p)
	}
	g.config.Threads.MemoModel = "testprov/llama3"
	if p, _ := g.memoRoute("cloud/small"); p != "testprov" {
		t.Fatalf("threads.memo_model does not win: %s", p)
	}
}

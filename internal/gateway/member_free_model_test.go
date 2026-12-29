package gateway

import (
	"context"
	"strings"
	"testing"

	"conduit/internal/ai"
	"conduit/internal/config"
	"conduit/internal/members"
)

// free prices g's providers: testprov is marked free, small costs $10 a
// million tokens, zero has an explicit price of 0.
func (g *modelGateway) free() {
	cfg := g.config.AI
	cfg.Providers = append([]config.ProviderConfig(nil), cfg.Providers...)
	cfg.Providers[0].Free = true
	cfg.PricingOverrides = map[string]config.PricingOverride{
		"small": {InputPerMToken: 10, OutputPerMToken: 10},
		"zero":  {},
	}
	g.config.AI = cfg
	g.ai.SetPricingResolver(ai.NewPricingResolverFromConfig(cfg))
}

// A model without a price runs for a member only on a provider marked free,
// and an explicit price of 0 does as well.
func TestMemberFreeModel_WhatIsAdmitted(t *testing.T) {
	for _, tc := range []struct {
		model string
		ok    bool
	}{
		{"testprov/some-local-model", true}, // marked free
		{"", true},                          // the default, on the free provider
		{"cloud/zero", true},                // priced at 0
		{"cloud/mystery-model", false},      // not marked, no price
	} {
		g := newMemberModelGateway(t)
		g.free()
		setTestMemberLimits(t, g.root, "m_ana", members.Limits{Model: tc.model})
		res := g.say("m_ana", "hi")
		if (res.Err == nil) != tc.ok {
			t.Errorf("%q: err %v, want admitted %v", tc.model, res.Err, tc.ok)
		}
		if got := memberDaySpend(t, g.Gateway, "m_ana"); got != 0 {
			t.Errorf("%q: charged $%v", tc.model, got)
		}
	}
}

// Neither a used-up budget nor one smaller than the reserve refuses a turn
// that costs nothing; a turn that costs money is refused, and the hourly
// limit holds for both.
func TestMemberFreeModel_BudgetDoesNotApply(t *testing.T) {
	g := newMemberModelGateway(t)
	g.free()
	setTestMemberLimits(t, g.root, "m_ana", members.Limits{DailyUSD: 1, MonthlyUSD: 1, MaxTurnsPerHour: 3})
	if err := g.members.AddCost("m_ana", 5); err != nil {
		t.Fatal(err)
	}
	if res := g.say("m_ana", "hi"); res.Err != nil {
		t.Fatalf("free turn over budget: %v", res.Err)
	}
	setTestMemberLimits(t, g.root, "m_ana", members.Limits{Model: "cloud/small", DailyUSD: 1, MonthlyUSD: 1, MaxTurnsPerHour: 3})
	if res := g.say("m_ana", "hi"); res.Err == nil || !strings.Contains(res.Err.Error(), "budget") {
		t.Fatalf("priced turn over budget: %v", res.Err)
	}
	setTestMemberLimits(t, g.root, "m_ana", members.Limits{TurnReserveUSD: 9, DailyUSD: 1, MonthlyUSD: 1, MaxTurnsPerHour: 3})
	for i := 0; i < 2; i++ {
		if res := g.say("m_ana", "hi"); res.Err != nil {
			t.Fatal(res.Err)
		}
	}
	if res := g.say("m_ana", "hi"); res.Err == nil || !strings.Contains(res.Err.Error(), members.ErrTurnRate.Error()) {
		t.Fatalf("over the hourly limit: %v", res.Err)
	}
}

// A free turn whose provider answers nothing moves to a model that costs money only
// while the member's budget allows it, and never to one without a price.
func TestMemberFreeModel_FallbackNeedsBudget(t *testing.T) {
	g := newMemberModelGateway(t)
	g.free()
	ai.SetEmptyFailoverRouter(g.ai)
	t.Cleanup(func() { ai.SetEmptyFailoverRouter(nil) })
	g.local.mute = true // an empty reply is the failure that moves a turn on the default model
	setTestMemberLimits(t, g.root, "m_ana", members.Limits{DailyUSD: 5})
	if res := g.say("m_ana", "hi"); res.Err != nil || len(g.cloud.models()) != 1 {
		t.Fatalf("within budget: err %v, cloud asked %v", res.Err, g.cloud.models())
	}
	if got := memberDaySpend(t, g.Gateway, "m_ana"); !near(got, 1) {
		t.Fatalf("the fallback was charged $%v, want $1", got)
	}
	if err := g.members.AddCost("m_ana", 5); err != nil {
		t.Fatal(err)
	}
	_ = g.say("m_ana", "hi")
	if got := g.cloud.models(); len(got) != 1 {
		t.Fatalf("over budget: cloud asked %v", got)
	}
	gate := memberFallbackGate(g.ai, members.Limits{}, func() bool { return false })
	for model, want := range map[string]bool{"testprov/llama3": true, "cloud/zero": true, "cloud/small": false, "cloud/mystery-model": false} {
		if got := gate(model); got != want {
			t.Errorf("fallback to %s = %v", model, got)
		}
	}
}

// A memo on a free model is written however the budget stands.
func TestMemberFreeModel_Memo(t *testing.T) {
	g := newMemberModelGateway(t)
	g.free()
	if err := g.members.AddCost("m_ana", 500); err != nil {
		t.Fatal(err)
	}
	if _, err := (memoSummarizer{g.Gateway}).Open(context.Background(), "m_ana"); err != nil {
		t.Fatal(err)
	}
	g.config.Threads.MemoModel = "cloud/small"
	if _, err := (memoSummarizer{g.Gateway}).Open(context.Background(), "m_ana"); err == nil {
		t.Fatal("a priced memo over budget was opened")
	}
}

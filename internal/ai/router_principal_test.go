package ai

import (
	"context"
	"testing"

	"conduit/internal/config"
	"conduit/internal/principal"
	"conduit/internal/sessions"
)

// PRIV-2 catalog: a member's turn (or work on a member's session) is
// offered only allowlisted tools; everyone else gets the catalog unchanged.
func TestMemberCatalog(t *testing.T) {
	all := []Tool{{Name: "Bash"}, {Name: "WebSearch"}, {Name: "MemorySearch"}, {Name: "Canvas"}, {Name: "skill_email"}, {Name: "NewTool"}}
	ana, _ := principal.Member("m_ana")
	names := func(ts []Tool) []string {
		out := make([]string, len(ts))
		for i, t := range ts {
			out[i] = t.Name
		}
		return out
	}
	member := memberCatalog(principal.With(context.Background(), ana), nil, all)
	if got := names(member); len(got) != 2 || got[0] != "WebSearch" || got[1] != "Canvas" {
		t.Fatalf("member catalog = %v", got)
	}
	recorded := &sessions.Session{Key: "s", Context: map[string]string{sessions.ContextPrincipal: "m_ana"}}
	if got := memberCatalog(context.Background(), recorded, all); len(got) != 2 {
		t.Fatalf("member session without a turn principal = %v", names(got))
	}
	if got := memberCatalog(principal.With(context.Background(), principal.Owner), recorded, all); len(got) != 2 {
		t.Fatalf("owner work on a member session got the owner catalog: %v", names(got))
	}
	if got := memberCatalog(principal.With(context.Background(), principal.Owner), nil, all); len(got) != len(all) {
		t.Fatalf("owner catalog changed: %v", names(got))
	}
	if got := memberCatalog(context.Background(), nil, all); len(got) != len(all) {
		t.Fatalf("system catalog changed: %v", names(got))
	}
}

// H1: every metered call adds to the turn's call ledger, including a call
// that failed but reported usage, so an interrupted turn is still charged.
func TestCallLedgerCollectsEveryCall(t *testing.T) {
	r, err := NewRouter(config.AIConfig{PricingOverrides: map[string]config.PricingOverride{
		"m1": {InputPerMToken: 1_000_000, OutputPerMToken: 0},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, l := WithCallLedger(context.Background())
	r.meterCall(ctx, "p", "m1", &GenerateResponse{Usage: Usage{PromptTokens: 2}}, nil, 1, nil)
	r.meterCall(ctx, "p", "m1", &GenerateResponse{Usage: Usage{PromptTokens: 3}}, context.Canceled, 1, nil)
	r.meterCall(ctx, "p", "m1", nil, context.Canceled, 1, nil)
	if got := l.Usage().CostUSD; got != 5 {
		t.Fatalf("ledger cost = %v, want 5", got)
	}
	// Without a ledger nothing is collected and nothing breaks.
	r.meterCall(context.Background(), "p", "m1", &GenerateResponse{Usage: Usage{PromptTokens: 1}}, nil, 1, nil)
}

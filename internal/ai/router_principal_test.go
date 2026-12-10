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
	all := []Tool{{Name: "Bash"}, {Name: "WebSearch"}, {Name: "Find"}, {Name: "Canvas"}, {Name: "skill_email"}, {Name: "NewTool"},
		{Name: "MemorySearch", Description: "owner search over the workspace", MemberDescription: "member search",
			Parameters: map[string]interface{}{"owner": true}, MemberParameters: map[string]interface{}{"member": true}},
		{Name: "Notes", Description: "notes"}}
	ana, _ := principal.Member("m_ana")
	names := func(ts []Tool) []string {
		out := make([]string, len(ts))
		for i, t := range ts {
			out[i] = t.Name
		}
		return out
	}
	member := memberCatalog(principal.WithMemory(principal.With(context.Background(), ana), true), nil, all)
	if got := names(member); len(got) != 4 || got[0] != "WebSearch" || got[1] != "Canvas" || got[2] != "MemorySearch" || got[3] != "Notes" {
		t.Fatalf("member catalog = %v", got)
	}
	// Phase 2: the member variant replaces the owner's description and
	// parameters, and the shared slice is not modified.
	if ms := member[2]; ms.Description != "member search" || ms.Parameters["member"] != true || ms.MemberDescription != "" {
		t.Fatalf("member MemorySearch = %+v", ms)
	}
	if all[6].Description != "owner search over the workspace" {
		t.Fatal("the shared catalog was modified")
	}
	// Memory off, or a path without the switch (a side call on a member's
	// session, owner work on it): no memory tools.
	recorded := &sessions.Session{Key: "s", Context: map[string]string{sessions.ContextPrincipal: "m_ana"}}
	for _, ctx := range []context.Context{context.Background(), principal.With(context.Background(), principal.Owner),
		principal.WithMemory(principal.With(context.Background(), ana), false)} {
		if got := memberCatalog(ctx, recorded, all); len(got) != 2 || got[0].Name != "WebSearch" || got[1].Name != "Canvas" {
			t.Fatalf("member catalog without memory = %v", names(got))
		}
	}
	// Owner and system: unchanged but for the member-only Notes.
	for _, ctx := range []context.Context{principal.With(context.Background(), principal.Owner), context.Background()} {
		got := memberCatalog(ctx, nil, all)
		if len(got) != len(all)-1 {
			t.Fatalf("owner/system catalog = %v", names(got))
		}
		for _, tl := range got {
			if tl.Name == "Notes" {
				t.Fatal("owner catalog has Notes")
			}
			if tl.Name == "MemorySearch" && tl.Description != "owner search over the workspace" {
				t.Fatal("owner got the member description")
			}
		}
	}
	// Without member-only tools the owner's slice is returned as is.
	plain := all[:6]
	if got := memberCatalog(principal.With(context.Background(), principal.Owner), nil, plain); &got[0] != &plain[0] || len(got) != len(plain) {
		t.Fatal("owner catalog copied without need")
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

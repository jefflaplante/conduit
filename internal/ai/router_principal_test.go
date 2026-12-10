package ai

import (
	"context"
	"testing"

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

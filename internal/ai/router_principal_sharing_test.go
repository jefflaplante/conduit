package ai

import (
	"context"
	"reflect"
	"testing"

	"conduit/internal/principal"
	"conduit/internal/sessions"
)

// Phase 3 catalog goldens. The owner's catalog has Shared and Relay only
// once the household has members (the gateway turns the owner's sharing
// switch on); without members it is exactly the phase 2 catalog. A
// member gets them only with their own sharing switch on; the system
// never does.
func TestCatalogSharingGoldens(t *testing.T) {
	all := []Tool{{Name: "Bash"}, {Name: "WebSearch"}, {Name: "Canvas"}, {Name: "Notes"}, {Name: "Brain"},
		{Name: "Shared"}, {Name: "Relay"}, {Name: "Message"}}
	names := func(ts []Tool) []string {
		out := make([]string, len(ts))
		for i, t := range ts {
			out[i] = t.Name
		}
		return out
	}
	ana, _ := principal.Member("m_ana")
	owner := principal.With(context.Background(), principal.Owner)
	memberCtx := principal.With(context.Background(), ana)
	cases := []struct {
		name string
		ctx  context.Context
		sess *sessions.Session
		want []string
	}{
		{"owner, no members", owner, nil, []string{"Bash", "WebSearch", "Canvas", "Brain", "Message"}},
		{"owner, household", principal.WithSharing(owner, true), nil, []string{"Bash", "WebSearch", "Canvas", "Brain", "Shared", "Relay", "Message"}},
		{"system, even with the switch", principal.WithSharing(context.Background(), true), nil, []string{"Bash", "WebSearch", "Canvas", "Brain", "Message"}},
		{"member, sharing off", memberCtx, nil, []string{"WebSearch", "Canvas"}},
		{"member, sharing on", principal.WithSharing(memberCtx, true), nil, []string{"WebSearch", "Canvas", "Shared", "Relay"}},
		{"member, memory and sharing on", principal.WithMemory(principal.WithSharing(memberCtx, true), true), nil,
			[]string{"WebSearch", "Canvas", "Notes", "Brain", "Shared", "Relay"}},
		// Owner work on a member's session gets the member's catalog
		// without any switch: no household tools.
		{"owner on a member session", principal.WithSharing(owner, true),
			&sessions.Session{Key: "s", Context: map[string]string{sessions.ContextPrincipal: "m_ana"}}, []string{"WebSearch", "Canvas"}},
	}
	for _, c := range cases {
		if got := names(memberCatalog(c.ctx, c.sess, all)); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

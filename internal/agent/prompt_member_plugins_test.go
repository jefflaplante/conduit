package agent

import (
	"context"
	"strings"
	"testing"

	"conduit/internal/ai"
	"conduit/internal/principal"
)

// A member's Plugins section is their own turn's plugins; without any the
// prompt is as before.
func TestMemberPromptPlugins(t *testing.T) {
	wsDir := memberCanaryWorkspace(t)
	alice, _ := principal.Member("m_alice")
	bob, _ := principal.Member("m_bob")
	base := principal.WithDisplayName(principal.With(context.Background(), alice), "Alice")
	render := func(ctx context.Context) string {
		return renderMemberCases(t, wsDir, nil, []memberPromptCase{{"turn", ctx, sessionWithModel("claude-sonnet-4-6")}})
	}
	plain := render(base)
	mp := ai.MemberPlugins{Principal: alice, Tools: []ai.Tool{{Name: "log_add"}}, Guide: "### log\nWrite it.", Waiting: []string{"fuel"}}
	got := render(ai.WithMemberPlugins(base, mp))
	checkMemberPromptHygiene(t, got)
	for _, want := range []string{"## Plugins", "### log\nWrite it.", "log_add", "Not started yet: fuel", "You cannot accept it for them"} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	mp.Principal = bob
	if render(ai.WithMemberPlugins(base, mp)) != plain {
		t.Error("another member's plugins changed the prompt")
	}
	if render(ai.WithMemberPlugins(base, ai.MemberPlugins{Principal: alice})) != plain {
		t.Error("a member without plugins has a changed prompt")
	}
	a, b := ai.MemberPlugins{Tools: []ai.Tool{{Name: "a"}}}, ai.MemberPlugins{Waiting: []string{"a"}}
	if a.CacheKey() == b.CacheKey() || a.CacheKey() == "" || (ai.MemberPlugins{}).CacheKey() != "" {
		t.Error("cache keys")
	}
}

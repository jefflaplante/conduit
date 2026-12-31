package agent

import (
	"context"
	"strings"
	"testing"

	"conduit/internal/principal"
)

// A member's Shared Skills section lists the skills shared with them; with none
// the prompt is as before.
func TestMemberPromptSkills(t *testing.T) {
	wsDir := memberCanaryWorkspace(t)
	ana, _ := principal.Member("m_ana")
	bo, _ := principal.Member("m_bo")
	base := principal.WithDisplayName(principal.With(context.Background(), ana), "Ana")
	render := func(ctx context.Context) string {
		return renderMemberCases(t, wsDir, nil, []memberPromptCase{{"turn", ctx, sessionWithModel("claude-sonnet-4-6")}})
	}
	plain := render(base)
	list := []principal.SkillInfo{{Name: "baking", Description: "Plan a bake"}}
	with := principal.WithSkills(base, list)
	got := render(with)
	checkMemberPromptHygiene(t, got)
	if !strings.Contains(got, "## Shared Skills") || !strings.Contains(got, "- baking: Plan a bake\n") {
		t.Error("the skill is not listed")
	}
	if render(principal.WithSkills(base, nil)) != plain {
		t.Error("no skills, but another prompt")
	}
	// What was admitted for one member is not another's.
	other := principal.WithDisplayName(principal.With(with, bo), "Ana")
	if strings.Contains(render(other), "baking") {
		t.Error("another member's skills are listed")
	}

	// The prompt cache keeps the lists apart.
	a := &ConduitAgentWithIntegration{promptBuilder: newMemberTestBuilder(t, wsDir)}
	s := sessionWithModel("claude-sonnet-4-6")
	text := func(ctx context.Context) string {
		blocks, err := a.BuildSystemPrompt(ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		return blocks[0].Text
	}
	if strings.Contains(text(base), "baking") || !strings.Contains(text(with), "baking") || strings.Contains(text(base), "baking") {
		t.Error("the cache mixed prompts with and without skills")
	}
}

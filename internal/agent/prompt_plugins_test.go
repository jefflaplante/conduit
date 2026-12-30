package agent

import (
	"context"
	"strings"
	"testing"

	"conduit/internal/ai"
	"conduit/internal/principal"
)

// The Plugins section is absent without plugins (the goldens pin that) and
// added whole, after Tooling, for the owner when a guide is set; a
// member's prompt never has it.
func TestPromptPluginsSection(t *testing.T) {
	wsDir := memberCanaryWorkspace(t)
	tools := []ai.Tool{{Name: "Read"}, {Name: "acme_add"}}
	render := func(ctx context.Context, guide string) string {
		pb := newMemberTestBuilderWith(t, wsDir, tools)
		pb.SetPluginGuide(guide)
		blocks, err := pb.Build(ctx, sessionWithModel("claude-sonnet-4-6"), false)
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		for _, blk := range blocks {
			b.WriteString(blk.Text)
		}
		return b.String()
	}
	owner := principal.With(context.Background(), principal.Owner)
	before := render(owner, "")
	if strings.Contains(before, "## Plugins") {
		t.Fatal("Plugins section without a guide")
	}
	guide := "### acme (tools acme_*)\nAcme things.\n\nUse acme_add to add."
	got := render(owner, guide)
	if !strings.Contains(got, "## Plugins\n") || !strings.Contains(got, guide) {
		t.Fatalf("Plugins section missing:\n%s", got)
	}
	if strings.Index(got, "## Plugins") < strings.Index(got, "## Tooling") {
		t.Error("Plugins section before Tooling")
	}

	m := principal.Principal{ID: "m_rex", Kind: principal.KindMember}
	if strings.Contains(render(principal.With(context.Background(), m), guide), "acme") {
		t.Error("member prompt carries the plugin guide")
	}

	long := strings.Repeat("x", PluginGuideMaxChars+50)
	pb := newTestPromptBuilder()
	pb.SetPluginGuide(long)
	if s := pb.buildPluginsSection(); len([]rune(s)) > PluginGuideMaxChars+400 {
		t.Errorf("section not capped: %d", len(s))
	}
}

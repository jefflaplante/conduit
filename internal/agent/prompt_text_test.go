package agent

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"conduit/internal/ai"
	"conduit/internal/config"
	"conduit/internal/sessions"
)

func promptWith(t *testing.T, ctx context.Context, tools ...string) string {
	t.Helper()
	var list []ai.Tool
	for _, n := range tools {
		list = append(list, ai.Tool{Name: n})
	}
	pb := NewPromptBuilder("conduit", "", config.AgentEmail{}, IdentityConfig{}, AgentCapabilities{}, list,
		nil, nil, nil, map[string]string{"fast": "glm-x", "smart": "claude-x", "studio": "local/m"}, nil, "", nil)
	blocks, err := pb.Build(ctx, &sessions.Session{Key: "s"}, false)
	if err != nil {
		t.Fatal(err)
	}
	return blocks[0].Text
}

// The prompt may name only tools the catalog carries: guidance about a tool
// the model does not have costs a failed call. With the tool there, its
// guidance must be too, or the first check passes on an empty prompt. Bash
// has no guidance of its own and only the first check.
func TestPromptNamesOnlyAvailableTools(t *testing.T) {
	names := []string{"MemorySearch", "Brain", "Message", "StatusUpdate", "SessionsSend", "SessionsSpawn", "Tts", "Gateway", "MQTT", "Bash"}
	bare := promptWith(t, context.Background())
	full := promptWith(t, context.Background(), names...)
	for _, n := range names {
		re := regexp.MustCompile(`\b` + n + `\b`)
		if n != "Gateway" && re.MatchString(bare) { // "[Gateway record" is not the tool
			t.Errorf("prompt without %s names it", n)
		}
		if n != "Bash" && !re.MatchString(full) {
			t.Errorf("prompt with %s has no guidance about it", n)
		}
	}
	if strings.Contains(full, "Tools: ") {
		t.Error("the prompt lists the tools again")
	}
}

func TestPromptNamesTheRoutedModel(t *testing.T) {
	if got := promptWith(t, context.Background()); strings.Contains(got, "model=") {
		t.Error("no model is known, yet the prompt names one")
	}
	if got := promptWith(t, ai.WithTurnModel(context.Background(), "glm-x")); !strings.Contains(got, "model=glm-x") {
		t.Error("prompt does not name the routed model")
	}
}

func TestPromptAliasesKeepNonClaudeNames(t *testing.T) {
	got := promptWith(t, context.Background())
	for _, want := range []string{"- fast: glm-x\n", "- smart: anthropic/claude-x\n", "- studio: local/m\n"} {
		if !strings.Contains(got+"\n", want) {
			t.Errorf("aliases lack %q", want)
		}
	}
}

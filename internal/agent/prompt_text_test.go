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
// the model does not have costs a failed call. The catalog itself is not
// enumerated in the prompt — every tool's name, description and schema
// travel in the request's tools array — so a prompt built with a tool need
// not name it; the Tooling section must point at the tools array and never
// restate the list.
func TestPromptNamesOnlyAvailableTools(t *testing.T) {
	names := []string{"MemorySearch", "Brain", "Message", "StatusUpdate", "SessionsSend", "SessionsSpawn", "Tts", "Gateway", "MQTT", "Bash"}
	bare := promptWith(t, context.Background())
	full := promptWith(t, context.Background(), append(names, "Write")...)
	for _, n := range names {
		re := regexp.MustCompile(`\b` + n + `\b`)
		if n != "Gateway" && re.MatchString(bare) { // "[Gateway record" is not the tool
			t.Errorf("prompt without %s names it", n)
		}
	}
	if strings.Contains(full, "Tools: ") {
		t.Errorf("full prompt still enumerates tool names in the Tooling section")
	}
	if !strings.Contains(full, "tools array") {
		t.Error("Tooling section does not point at the request's tools array")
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

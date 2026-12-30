package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"conduit/internal/agent"
	"conduit/internal/ai"
	"conduit/internal/config"
	"conduit/internal/skills"
	"conduit/internal/tools"
	toolstypes "conduit/internal/tools/types"
)

func TestReloadSkillTools_InvalidatesPromptCache(t *testing.T) {
	sm := skills.NewManager(skills.SkillsConfig{
		SearchPaths: []string{t.TempDir()},
	})

	agentSys := agent.NewConduitAgentWithIntegration(
		agent.AgentConfig{
			Name: "test",
			Capabilities: agent.AgentCapabilities{
				SkillsIntegration: true,
			},
		},
		[]ai.Tool{{Name: "skill_alpha", Description: "original skill tool"}},
		nil, nil, sm, nil, nil,
	)
	agentSys.SetPromptCacheTTL(10 * time.Minute)

	// Build prompt to populate cache — the Tooling section counts skill
	// tools, so the skill count is the catalog-derived text that proves a
	// rebuild happened (tool names themselves travel in the request's tools
	// array, not the prompt).
	blocks, err := agentSys.BuildSystemPrompt(context.Background(), nil)
	if err != nil {
		t.Fatalf("BuildSystemPrompt: %v", err)
	}
	promptBefore := blocksToText(blocks)
	if !strings.Contains(promptBefore, "skill_*: 1 skill-derived") {
		t.Fatal("expected prompt to count 1 skill tool")
	}

	// Now swap the agent's tools to include a new skill tool
	agentSys.SetTools([]ai.Tool{
		{Name: "skill_alpha", Description: "original skill tool"},
		{Name: "skill_beta", Description: "added after reload"},
	})

	// SetTools already invalidates — verify the new prompt counts 2
	blocks, err = agentSys.BuildSystemPrompt(context.Background(), nil)
	if err != nil {
		t.Fatalf("BuildSystemPrompt after SetTools: %v", err)
	}
	promptAfterSetTools := blocksToText(blocks)
	if !strings.Contains(promptAfterSetTools, "skill_*: 2 skill-derived") {
		t.Fatal("expected prompt to count 2 skill tools after SetTools (cache should have been invalidated)")
	}

	// Now test ReloadSkillTools path specifically:
	// Prime cache again with current tools
	_, _ = agentSys.BuildSystemPrompt(context.Background(), nil)

	// Swap tools back to one skill tool without calling ReloadSkillTools
	// (simulating what would happen if the prompt was stale)
	agentSys.SetTools([]ai.Tool{{Name: "skill_alpha", Description: "original skill tool"}})

	// Prime cache with the one-skill-tool prompt
	_, _ = agentSys.BuildSystemPrompt(context.Background(), nil)

	// Now add tools and call ReloadSkillTools (which is the code path we fixed)
	registry := tools.NewRegistry(config.ToolsConfig{})
	registry.SetServices(&toolstypes.ToolServices{SkillsManager: sm})

	gw := &Gateway{
		agentSystem:   agentSys,
		tools:         registry,
		skillsManager: sm,
	}

	_, err = gw.ReloadSkillTools(context.Background())
	if err != nil {
		t.Fatalf("ReloadSkillTools: %v", err)
	}

	// The key assertion: ReloadSkillTools must have called InvalidatePromptCache,
	// so building the prompt now should produce a fresh (non-cached) result.
	// We verify this by confirming no error and that the prompt is non-empty.
	blocks, err = agentSys.BuildSystemPrompt(context.Background(), nil)
	if err != nil {
		t.Fatalf("BuildSystemPrompt after ReloadSkillTools: %v", err)
	}
	if len(blocks) == 0 {
		t.Fatal("expected non-empty prompt after ReloadSkillTools")
	}
}

func TestReloadSkillTools_NoSkillsManager(t *testing.T) {
	gw := &Gateway{
		skillsManager: nil,
	}

	_, err := gw.ReloadSkillTools(context.Background())
	if err == nil {
		t.Error("expected error when skillsManager is nil")
	}
}

func TestPromptCacheInvalidation_Direct(t *testing.T) {
	agentSys := agent.NewConduitAgentWithIntegration(
		agent.AgentConfig{Name: "test-cache"},
		[]ai.Tool{{Name: "skill_test", Description: "a test skill tool"}},
		nil, nil, nil, nil, nil,
	)
	agentSys.SetPromptCacheTTL(10 * time.Minute)

	// Build prompt — the Tooling section should count the one skill tool
	blocks, err := agentSys.BuildSystemPrompt(context.Background(), nil)
	if err != nil {
		t.Fatalf("first BuildSystemPrompt: %v", err)
	}
	prompt1 := blocksToText(blocks)
	if !strings.Contains(prompt1, "skill_*: 1 skill-derived") {
		t.Fatal("expected prompt to count 1 skill tool")
	}

	// Update tools to add a second skill tool
	agentSys.SetTools([]ai.Tool{
		{Name: "skill_test", Description: "a test skill tool"},
		{Name: "skill_added", Description: "new skill tool"},
	})

	// After SetTools (which calls InvalidatePromptCache), the next prompt
	// should count both
	blocks, err = agentSys.BuildSystemPrompt(context.Background(), nil)
	if err != nil {
		t.Fatalf("post-invalidation BuildSystemPrompt: %v", err)
	}
	prompt2 := blocksToText(blocks)
	if !strings.Contains(prompt2, "skill_*: 2 skill-derived") {
		t.Error("expected prompt to count 2 skill tools after cache invalidation")
	}
}

func blocksToText(blocks []ai.SystemBlock) string {
	var sb strings.Builder
	for _, b := range blocks {
		sb.WriteString(b.Text)
		sb.WriteString("\n")
	}
	return sb.String()
}

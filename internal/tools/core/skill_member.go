package core

import (
	"context"
	"strings"

	"conduit/internal/principal"
	toolargs "conduit/internal/tools/args"
	"conduit/internal/tools/types"
)

// SkillTool reads a skill the owner shares with the household. It is
// member-only (the owner has the skills themselves) and gives text: no
// script, action or file of a skill is reached through it.
type SkillTool struct {
	services *types.ToolServices
}

// NewSkillTool creates the Skill tool.
func NewSkillTool(services *types.ToolServices) *SkillTool { return &SkillTool{services: services} }

func (t *SkillTool) Name() string { return "Skill" }

func (t *SkillTool) Description() string {
	return "Read the instructions of a skill listed under Shared Skills, before doing the task it is for."
}

func (t *SkillTool) Parameters() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"name": map[string]interface{}{"type": "string", "description": "The skill's name, as listed"},
		},
		"required": []string{"name"},
	}
}

func (t *SkillTool) Execute(ctx context.Context, args map[string]interface{}) (*types.ToolResult, error) {
	p, _ := principal.From(ctx)
	svc := t.services.For(p).Skills
	if !p.IsMember() || svc == nil {
		return types.NewErrorResult("not_available", "no skills are shared with this account"), nil
	}
	text, err := svc.Skill(ctx, strings.TrimSpace(toolargs.GetString(args, "name", "")))
	if err != nil {
		return types.NewErrorResult("not_found", err.Error()), nil
	}
	return &types.ToolResult{Success: true, Content: "Only these instructions are shared. Commands, scripts and files they name are not available here: do the rest with your own tools, and say what you could not do.\n\n" + text}, nil
}

// SelfTest implements types.SelfTester.
func (t *SkillTool) SelfTest(context.Context, *types.SelfTestOptions) *types.SelfTestResult {
	if t.services == nil || t.services.Members == nil {
		return &types.SelfTestResult{Status: types.SelfTestStatusFailed, Message: "This gateway keeps no household members"}
	}
	return &types.SelfTestResult{Status: types.SelfTestStatusOK, Message: "Members can read the skills the owner shares", Capabilities: []string{"read"}}
}

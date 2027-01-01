package core

import (
	"context"
	"fmt"
	"time"

	toolargs "conduit/internal/tools/args"
	"conduit/internal/tools/types"
)

// SessionsSpawnTool spawns new sub-agent sessions
type SessionsSpawnTool struct {
	services *types.ToolServices
}

func NewSessionsSpawnTool(services *types.ToolServices) *SessionsSpawnTool {
	return &SessionsSpawnTool{services: services}
}

// DefaultSubAgentTimeoutSeconds is the default wall-clock budget for a
// sub-agent chain (initial call + every tool/post-tool round). bd-109l
// (sd-bd-3ose fix 4): deep chains legitimately consume 4-6 minutes, so 300s
// left zero slack for provider stalls. It is a circuit breaker, not a plan:
// the tool loop stops a sub-agent that gets nowhere long before, and has one
// that runs out of time write a hand-off (docs/task-runs.md).
const DefaultSubAgentTimeoutSeconds = 1800

// normalizeSubAgentTimeoutSeconds guards the chain deadline: WithTimeout(ctx, 0)
// would kill a sub-agent instantly (the silent-death class bd-109l targets), so
// explicit 0/negative values fall back to the default instead of passing through.
func normalizeSubAgentTimeoutSeconds(n int) int {
	if n <= 0 {
		return DefaultSubAgentTimeoutSeconds
	}
	return n
}

func (t *SessionsSpawnTool) Name() string {
	return "SessionsSpawn"
}

func (t *SessionsSpawnTool) Description() string {
	return "Start a sub-agent on a task in the background. Only this call delegates work; saying that you will does not. " +
		"When it finishes or fails, the result comes back to you automatically as a new turn. Do not poll or wait for it: end your turn."
}

func (t *SessionsSpawnTool) Parameters() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"task": map[string]interface{}{
				"type":        "string",
				"description": "The complete instructions. The sub-agent sees nothing else, not even this conversation.",
			},
			"model": map[string]interface{}{
				"type":        "string",
				"description": "Model to use; omit for the default",
			},
			"label": map[string]interface{}{
				"type":        "string",
				"description": "Name to refer to it by later",
			},
			"timeoutSeconds": map[string]interface{}{
				"type":        "integer",
				"description": "Stop it after this long",
				"default":     DefaultSubAgentTimeoutSeconds,
			},
			"announce": map[string]interface{}{
				"type":        "boolean",
				"description": "Also post the result to the user",
				"default":     true,
			},
		},
		"required": []string{"task"},
	}
}

func (t *SessionsSpawnTool) Execute(ctx context.Context, args map[string]interface{}) (*types.ToolResult, error) {
	task, ok := args["task"].(string)
	if !ok {
		return &types.ToolResult{
			Success: false,
			Error:   "task parameter is required and must be a string",
		}, nil
	}

	agentId := toolargs.GetString(args, "agentId", "")
	model := toolargs.GetString(args, "model", "")
	label := toolargs.GetString(args, "label", "")
	timeoutSeconds := normalizeSubAgentTimeoutSeconds(toolargs.GetInt(args, "timeoutSeconds", DefaultSubAgentTimeoutSeconds))
	announce := toolargs.GetBool(args, "announce", true) // Default: announce results

	if t.services.Gateway == nil {
		return &types.ToolResult{
			Success: false,
			Error:   "gateway service not available",
		}, nil
	}

	// Spawn sub-agent with optional announcement
	sessionKey, err := t.services.Gateway.SpawnSubAgentWithCallback(
		ctx, task, agentId, model, label, timeoutSeconds,
		types.RequestChannelID(ctx), types.RequestUserID(ctx), announce, nil,
	)
	if err != nil {
		return &types.ToolResult{
			Success: false,
			Error:   fmt.Sprintf("failed to spawn sub-agent: %v", err),
		}, nil
	}

	resultMsg := fmt.Sprintf("Sub-agent spawned (session: %s, task: %q).", sessionKey, truncateTask(task, 80))
	if !announce {
		resultMsg += " Running quietly — the result will be delivered to you automatically when it finishes; no need to poll."
	}

	return &types.ToolResult{
		Success: true,
		Content: resultMsg,
		Data: map[string]interface{}{
			"sessionKey":     sessionKey,
			"task":           task,
			"agentId":        agentId,
			"model":          model,
			"label":          label,
			"timeoutSeconds": timeoutSeconds,
			"announce":       announce,
		},
	}, nil
}

func truncateTask(task string, maxLen int) string {
	if len(task) <= maxLen {
		return task
	}
	return task[:maxLen] + "..."
}

// SelfTest implements types.SelfTester for SessionsSpawnTool.
func (t *SessionsSpawnTool) SelfTest(ctx context.Context, opts *types.SelfTestOptions) *types.SelfTestResult {
	start := time.Now()

	if opts == nil {
		opts = types.DefaultSelfTestOptions()
	}

	result := &types.SelfTestResult{
		Status:   types.SelfTestStatusOK,
		TestedAt: time.Now(),
	}

	deps := []types.DependencyStatus{}

	// Check Gateway service - required for spawning sub-agents
	gatewayDep := types.DependencyStatus{
		Name:     "GatewayService",
		Required: true,
	}

	if t.services == nil || t.services.Gateway == nil {
		gatewayDep.Available = false
		gatewayDep.Status = "not_configured"
		gatewayDep.Message = "Gateway service not available"
		result.Status = types.SelfTestStatusFailed
		result.Message = "SessionsSpawn tool is not functional: gateway service unavailable"
		result.Suggestions = []string{
			"Ensure gateway is properly initialized",
			"Check that ToolServices has Gateway set",
		}
	} else {
		gatewayDep.Available = true
		gatewayDep.Status = "connected"
		result.Capabilities = []string{"spawn_subagent", "async_tasks", "announce_results"}
		result.Status = types.SelfTestStatusOK
		result.Message = "SessionsSpawn tool is fully functional"
	}
	deps = append(deps, gatewayDep)

	result.Dependencies = deps
	result.TestDuration = time.Since(start)

	if opts.IncludeExamples && result.IsFunctional() {
		result.Examples = []types.ToolExample{
			{
				Name:        "Spawn sub-agent with announcement",
				Description: "Spawn a sub-agent that announces results when complete",
				Args: map[string]interface{}{
					"task":     "Research the topic and summarize findings",
					"announce": true,
				},
				Expected: "Sub-agent spawned; results will be announced to user when complete",
			},
			{
				Name:        "Spawn quiet sub-agent",
				Description: "Spawn a sub-agent for background work without announcement",
				Args: map[string]interface{}{
					"task":           "Process data in the background",
					"announce":       false,
					"timeoutSeconds": 600,
				},
				Expected: "Sub-agent spawned quietly; its result wakes this session automatically when complete",
			},
		}
	}

	return result
}

package core

import (
	"context"
	"fmt"
	"time"

	"conduit/internal/tools/types"
)

// GatewayTool provides gateway management operations
type GatewayTool struct {
	services *types.ToolServices
}

func NewGatewayTool(services *types.ToolServices) *GatewayTool {
	return &GatewayTool{services: services}
}

func (t *GatewayTool) Name() string {
	return "Gateway"
}

func (t *GatewayTool) Description() string {
	return "Inspect and operate the gateway you run on: status, channels, configuration, metrics, skills. This is the only way to change config.json; Bash, Write and Edit refuse to write it."
}

func (t *GatewayTool) Parameters() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"action": map[string]interface{}{
				"type": "string",
				"enum": []string{
					"status", "restart", "channels", "enable_channel", "disable_channel",
					"config", "update_config", "metrics", "version", "debug_prompt",
					"reload_skills",
				},
				"description": "Operation; see the action details",
			},
			"channelId": map[string]interface{}{
				"type":        "string",
				"description": "Channel for enable_channel and disable_channel",
			},
			"session": map[string]interface{}{
				"type":        "string",
				"description": "debug_prompt: session key (default: this session)",
			},
			"config": map[string]interface{}{
				"type": "object",
				"description": "Changes for update_config, merge-patch style: nested objects merge, other values replace, null deletes. " +
					"Top-level keys may be dot-paths; array elements are addressed by their \"name\" (providers, channels). " +
					"Example: {\"ai.providers.z-ai.timeout_seconds\": 600}. Secrets only as ${ENV_VAR} references.",
			},
			"config_file": map[string]interface{}{
				"type": "string",
				"description": "update_config, instead of config: the whole file as JSON, usually an edited copy of what action=config with raw=true returned. " +
					"Leave \"[redacted]\" values as they are to keep the secret.",
			},
			"raw": map[string]interface{}{
				"type":        "boolean",
				"description": "config: return the config file itself, secrets redacted, instead of a summary",
			},
		},
		"required": []string{"action"},
	}
}

func (t *GatewayTool) GetActionDocs() map[string]types.ActionDoc {
	return map[string]types.ActionDoc{
		"status": {
			Description: "Run state and version.",
			Returns:     "status, version (plus any other fields the gateway reports)",
		},
		"restart": {
			Description: "Restart the gateway once the owner approves in chat; refused in cron, heartbeat, sub-agent and wake turns.",
			Returns:     "pending approval; the restart starts once the owner approves",
		},
		"channels": {
			Description: "Every channel with its status.",
			Returns:     "per-channel status, status message, message count and other adapter details",
		},
		"enable_channel": {
			Description:    "Turn a channel on.",
			RequiredParams: []string{"channelId"},
			Returns:        "confirmation with channelId and timestamp",
		},
		"disable_channel": {
			Description:    "Turn a channel off.",
			RequiredParams: []string{"channelId"},
			Returns:        "confirmation with channelId and timestamp",
		},
		"config": {
			Description:    "AI providers, models and workspace settings; raw=true returns the whole file.",
			OptionalParams: []string{"raw"},
			Returns:        "AI providers/models and workspace settings, or the whole file (raw), secrets redacted",
		},
		"update_config": {
			Description: "Propose a change to the configuration. The owner sees the difference and must approve it in chat, so it is refused in " +
				"non-interactive turns. Settings of existing providers, pricing overrides, call_log and subagent_default_model apply " +
				"at once; other keys are saved and need a restart.",
			RequiredParams: []string{"config or config_file"},
			Returns:        "pending approval; once approved, the keys applied live, the keys saved for restart, and their redacted values",
		},
		"metrics": {
			Description: "Performance metrics.",
			Returns:     "whatever metrics the gateway reports, as key: value lines",
		},
		"version": {
			Description: "Version string.",
			Returns:     "version string",
		},
		"debug_prompt": {
			Description:    "Sections of the system prompt with their sizes and whether they were included.",
			OptionalParams: []string{"session"},
			Returns:        "section list with priority, char count, inclusion status",
		},
		"reload_skills": {
			Description: "Load added, edited and deleted SKILL.md files without a restart. Use it after you write one.",
			Returns:     "count of skill tools registered after reload",
		},
	}
}

func (t *GatewayTool) Execute(ctx context.Context, args map[string]interface{}) (*types.ToolResult, error) {
	action, ok := args["action"].(string)
	if !ok {
		return &types.ToolResult{
			Success: false,
			Error:   "action parameter is required and must be a string",
		}, nil
	}

	// Check if gateway service is available
	if t.services.Gateway == nil {
		return &types.ToolResult{
			Success: false,
			Error:   "gateway service not available",
		}, nil
	}

	switch action {
	case "status":
		return t.getStatus(ctx)
	case "restart":
		return t.restart(ctx)
	case "channels":
		return t.getChannels(ctx)
	case "enable_channel":
		return t.enableChannel(ctx, args)
	case "disable_channel":
		return t.disableChannel(ctx, args)
	case "config":
		if raw, _ := args["raw"].(bool); raw {
			return t.getConfigFile(ctx)
		}
		return t.getConfig(ctx)
	case "update_config":
		return t.updateConfig(ctx, args)
	case "metrics":
		return t.getMetrics(ctx)
	case "version":
		return t.getVersion(ctx)
	case "debug_prompt":
		return t.debugPrompt(ctx, args)
	case "reload_skills":
		return t.reloadSkills(ctx)
	default:
		return &types.ToolResult{
			Success: false,
			Error:   fmt.Sprintf("unknown action: %s", action),
		}, nil
	}
}

// SelfTest implements types.SelfTester for GatewayTool.
func (t *GatewayTool) SelfTest(ctx context.Context, opts *types.SelfTestOptions) *types.SelfTestResult {
	start := time.Now()

	if opts == nil {
		opts = types.DefaultSelfTestOptions()
	}

	result := &types.SelfTestResult{
		Status:       types.SelfTestStatusOK,
		Capabilities: []string{},
		TestedAt:     time.Now(),
	}

	deps := []types.DependencyStatus{}

	// Check Gateway service - required for all operations
	gatewayDep := types.DependencyStatus{
		Name:     "GatewayService",
		Required: true,
	}

	if t.services == nil || t.services.Gateway == nil {
		gatewayDep.Available = false
		gatewayDep.Status = "not_configured"
		gatewayDep.Message = "Gateway service not available in ToolServices"
		result.Status = types.SelfTestStatusFailed
		result.Message = "Gateway tool is not functional: gateway service unavailable"
		result.Suggestions = []string{
			"Ensure gateway is properly initialized",
			"Check that ToolServices has Gateway set",
		}
	} else {
		gatewayDep.Available = true
		gatewayDep.Status = "connected"
		result.Capabilities = []string{
			"status", "restart", "channels", "enable_channel", "disable_channel",
			"config", "update_config", "metrics", "version", "debug_prompt", "reload_skills",
		}
		result.Status = types.SelfTestStatusOK
		result.Message = "Gateway tool is fully functional"

		// Get verbose details if requested
		if opts.Verbose {
			status, err := t.services.Gateway.GetGatewayStatus()
			if err == nil {
				result.Details = map[string]interface{}{
					"gateway_status": status,
					"version":        t.services.Gateway.GetVersion(),
				}
			}
		}
	}
	deps = append(deps, gatewayDep)

	result.Dependencies = deps
	result.TestDuration = time.Since(start)

	if opts.IncludeExamples && result.IsFunctional() {
		result.Examples = []types.ToolExample{
			{
				Name:        "Get gateway status",
				Description: "Check gateway health, uptime, and connection stats",
				Args: map[string]interface{}{
					"action": "status",
				},
				Expected: "Returns uptime, health status, active connections, and message counts",
			},
			{
				Name:        "List channels",
				Description: "Get status of all configured channels",
				Args: map[string]interface{}{
					"action": "channels",
				},
				Expected: "Returns per-channel status including enabled state and message counts",
			},
			{
				Name:        "Get metrics",
				Description: "View gateway performance metrics",
				Args: map[string]interface{}{
					"action": "metrics",
				},
				Expected: "Returns requests/min, response times, error rate, and token usage",
			},
			{
				Name:        "Reload skills",
				Description: "Hot-reload skill tools from SKILL.md files",
				Args: map[string]interface{}{
					"action": "reload_skills",
				},
				Expected: "Reloads all skills and reports count of registered skill tools",
			},
		}
	}

	return result
}

// GetUsageExamples implements types.UsageExampleProvider for GatewayTool.
func (t *GatewayTool) GetUsageExamples() []types.ToolExample {
	return []types.ToolExample{
		{
			Name:        "Get gateway status",
			Description: "Check gateway health, uptime, and connection stats",
			Args: map[string]interface{}{
				"action": "status",
			},
			Expected: "Returns uptime, health status, active connections, and message counts",
		},
		{
			Name:        "List channels",
			Description: "Get status of all configured channels",
			Args: map[string]interface{}{
				"action": "channels",
			},
			Expected: "Returns per-channel status including enabled state and message counts",
		},
		{
			Name:        "Get metrics",
			Description: "View gateway performance metrics",
			Args: map[string]interface{}{
				"action": "metrics",
			},
			Expected: "Returns requests/min, response times, error rate, and token usage",
		},
		{
			Name:        "Debug system prompt",
			Description: "Inspect system prompt sections and budget allocation",
			Args: map[string]interface{}{
				"action": "debug_prompt",
			},
			Expected: "Returns section list with priority, char count, and inclusion status",
		},
		{
			Name:        "Reload skills",
			Description: "Hot-reload skill tools from SKILL.md files",
			Args: map[string]interface{}{
				"action": "reload_skills",
			},
			Expected: "Reloads all skills and reports count of registered skill tools",
		},
	}
}

// IncludeDataInModelOutput: conduit-31jg.39 opted this tool in because its
// formatters produced near-empty Content. conduit-31jg.71 fixed the
// formatters so Content carries every field (the config action appends the
// full redacted JSON), which made Data a duplicate — and for debug_prompt it
// re-sent the whole system prompt text. Opted out to save tokens.
func (t *GatewayTool) IncludeDataInModelOutput() bool { return false }

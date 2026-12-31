package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"conduit/internal/config"
	"conduit/internal/sessions"
	"conduit/internal/version"
)

// GetSessionStatus returns status for a session
func (g *Gateway) GetSessionStatus(ctx context.Context, sessionKey string) (map[string]interface{}, error) {
	session, err := g.sessions.GetSession(sessionKey)
	if err != nil {
		return nil, err
	}
	// A member's session is not described to anyone else (multi-user
	// design AUTO-1); one answer for "missing" and "not yours".
	if foreignMemberSession(ctx, session) {
		return nil, fmt.Errorf("session not found: %s", sessionKey)
	}

	return map[string]interface{}{
		"session_key":    session.Key,
		"user_id":        session.UserID,
		"channel_id":     session.ChannelID,
		"message_count":  session.MessageCount,
		"created_at":     session.CreatedAt,
		"updated_at":     session.UpdatedAt,
		"context":        session.Context,
		"context_budget": ContextBudgetFromSession(session).ToMap(),
		"fuel_gauge":     g.GetFuelGauge(5).ToMap(),
		// conduit-38cz: sub-agents this session spawned (running and
		// recently finished).
		"sub_agents": subAgentStatusList(g.turns().SubAgents(session.Key)),
	}, nil
}

// GetGatewayStatus returns gateway status
func (g *Gateway) GetGatewayStatus() (map[string]interface{}, error) {
	status := map[string]interface{}{
		"status":  "running",
		"version": version.Info(),
		// conduit-2qes: update_config outcomes (counts only, no keys/values).
		"config_updates": g.ConfigUpdateMetrics().ToMap(),
	}
	// no-anthropic-routing: every configured provider with its routable
	// flag, and where image analysis runs.
	if g.ai != nil {
		status["providers"] = providerStatusList(g.ai)
		status["non_routable_providers"] = nonRoutableProviders(g.ai)
		if v := g.visionStatus(); v != nil {
			status["vision"] = v
		}
	}
	return status, nil
}

// RestartGateway initiates a graceful restart via the ShutdownManager.
func (g *Gateway) RestartGateway(ctx context.Context) error {
	if g.shutdownMgr == nil {
		return fmt.Errorf("shutdown manager not initialized")
	}
	g.shutdownMgr.SetTriggerAction("gateway_tool")
	return g.shutdownMgr.BeginShutdown("gateway tool restart", 30*time.Second)
}

// GetChannelStatus returns channel adapter status. Configured channels whose
// adapter failed to start are included (status "error", details
// retry_pending) by channels.Manager.GetStatus.
func (g *Gateway) GetChannelStatus() (map[string]interface{}, error) {
	status := g.channelManager.GetStatus()
	result := make(map[string]interface{})
	for k, v := range status {
		result[k] = v
	}
	return result, nil
}

// EnableChannel brings a configured channel up: no-op when it is healthy,
// restart when its adapter is unhealthy, create it when it failed to start
// or was disabled (bd-twb0). The logic lives in channels.Manager.
func (g *Gateway) EnableChannel(ctx context.Context, channelID string) error {
	if g.channelManager == nil {
		return fmt.Errorf("channel manager not initialized")
	}
	return g.channelManager.EnsureAdapter(channelID)
}

// DisableChannel stops a channel's adapter (or drops it from the start
// retry queue) until EnableChannel or a gateway restart.
func (g *Gateway) DisableChannel(ctx context.Context, channelID string) error {
	if g.channelManager == nil {
		return fmt.Errorf("channel manager not initialized")
	}
	return g.channelManager.RemoveAdapter(channelID)
}

// GetConfiguration returns the AI and workspace configuration for the
// Gateway tool, with every secret (provider API keys, OAuth access/refresh
// tokens, client secrets, URL passwords) replaced by config.RedactedValue.
// The result reaches the model and the transcript (conduit-31jg.56). It
// reflects live config updates (conduit-rmho).
func (g *Gateway) GetConfiguration() (map[string]interface{}, error) {
	cfg := g.currentConfig()
	if cfg == nil {
		return nil, fmt.Errorf("configuration not loaded")
	}
	ai, err := config.Redacted(cfg.AI)
	if err != nil {
		return nil, err
	}
	workspace, err := config.Redacted(cfg.Workspace)
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{
		"ai":        ai,
		"workspace": workspace,
	}, nil
}

// GetMetrics returns gateway metrics
func (g *Gateway) GetMetrics() (map[string]interface{}, error) {
	return map[string]interface{}{
		"uptime": "unknown",
	}, nil
}

// GetVersion returns the gateway version
func (g *Gateway) GetVersion() string {
	return version.Info()
}

// ReloadSkillTools rediscovers skills from the filesystem and re-registers them
// in the tool registry. Returns the count of skill tools now registered.
func (g *Gateway) ReloadSkillTools(ctx context.Context) (int, error) {
	if g.skillsManager == nil {
		return 0, fmt.Errorf("skills system not configured")
	}
	// Rediscover skills from filesystem
	if err := g.skillsManager.ReloadSkills(ctx); err != nil {
		return 0, fmt.Errorf("failed to reload skills: %w", err)
	}
	// Re-register skill tools in the registry
	count := g.tools.RefreshSkillTools()
	if g.agentSystem != nil {
		g.agentSystem.SetTools(convertToolsToAIFormat(g.tools))
		g.agentSystem.InvalidatePromptCache()
	}
	if g.mcpServer != nil {
		g.mcpServer.RegisterTools()
	}
	slog.Info("Skills hot-reloaded", "skill_tools", count)
	return count, nil
}

// GetSystemPromptDebug returns debug info about the system prompt for a session.
func (g *Gateway) GetSystemPromptDebug(ctx context.Context, sessionKey string) (map[string]interface{}, error) {
	var session *sessions.Session
	if sessionKey != "" {
		s, err := g.sessions.GetSession(sessionKey)
		if err != nil {
			return nil, fmt.Errorf("session %q not found: %w", sessionKey, err)
		}
		session = s
	}

	debug, err := g.agentSystem.BuildSystemPromptDebug(ctx, session)
	if err != nil {
		return nil, fmt.Errorf("failed to build prompt debug: %w", err)
	}

	sections := make([]map[string]interface{}, len(debug.Sections))
	for i, s := range debug.Sections {
		sections[i] = map[string]interface{}{
			"name":     s.Name,
			"priority": s.Priority,
			"chars":    s.Chars,
			"included": s.Included,
		}
	}

	return map[string]interface{}{
		"prompt_text":        debug.PromptText,
		"total_chars":        debug.TotalChars,
		"estimated_tokens":   debug.EstimatedTokens,
		"context_window":     debug.ContextWindow,
		"budget_chars":       debug.BudgetChars,
		"budget_constrained": debug.BudgetConstrained,
		"sections":           sections,
		"dropped_sections":   debug.DroppedSections,
	}, nil
}

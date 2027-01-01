package gateway

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"conduit/internal/config"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/sessions"
	"conduit/internal/tools/debuglog"
	"conduit/internal/version"
)

// handleCommand handles slash commands and returns true if handled
func (g *Gateway) handleCommand(ctx context.Context, msg *protocol.IncomingMessage, session *sessions.Session) bool {
	text := strings.TrimSpace(msg.Text)

	// Multi-user phase 1: a member's chat gets only the member commands,
	// and no command acts on a session of another principal when either
	// side is a member (/reset, /goodbye, /context ...).
	if p, _ := principal.From(ctx); strings.HasPrefix(text, "/") {
		if p.IsMember() && !g.memberMayRun(p, text) {
			g.sendCommandResponse(msg, memberCommandRefusal)
			return true
		}
		if p.IsMember() && memberHelp(text) {
			g.sendCommandResponse(msg, g.memberHelpText(p))
			return true
		}
		if p.IsMember() && isMemberPluginsCommand(text) {
			g.sendPlainCommandResponse(msg, g.memberPluginsCommand(ctx, p, text, msg.ChannelID))
			return true
		}
		if p.IsMember() && isMemberRemindersCommand(text) {
			g.sendPlainCommandResponse(msg, g.memberRemindersCommand(ctx, p, text))
			return true
		}
		if p.IsMember() && isMemberReflectionCommand(text) {
			g.sendCommandResponse(msg, g.memberReflectionCommand(ctx, p, text, msg.ChannelID))
			return true
		}
		if sp, rec := sessionPrincipal(session); rec && sp != p && (sp.IsMember() || p.IsMember()) {
			g.sendCommandResponse(msg, errForeignSession.Error())
			return true
		}
		if p.IsMember() && isModelCommand(text) {
			answer, _ := g.memberModelCommand(p, session, text)
			g.sendPlainCommandResponse(msg, answer)
			return true
		}
	}

	// Check for /goodbye or /end commands (SPAR reflection + session end)
	if text == "/goodbye" || text == "/end" {
		log.Printf("Processing %s command for session: %s", text, session.Key)

		// Fire Go-only reflection metrics for substantive sessions.
		// Channel commands don't have a streaming path back to the model,
		// so this is a low-confidence trigger (Go-computed metrics only).
		if g.cognition.ReflectionEnabled() && session.MessageCount > 2 {
			reflCtx, reflCancel := context.WithTimeout(ctx, 5*time.Second)
			g.reflectHighConfidencePost(reflCtx, session)
			reflCancel()
		}

		// Clear session messages
		if err := g.sessions.ClearSessionMessages(session.Key); err != nil {
			log.Printf("Error clearing session messages: %v", err)
			g.sendCommandResponse(msg, "❌ Failed to end session. Please try again.")
			return true
		}
		_ = g.sessions.SetSessionContext(session.Key, "last_prompt_tokens", "")
		_ = g.sessions.SetSessionContext(session.Key, "last_completion_tokens", "")
		_ = g.sessions.SetSessionContext(session.Key, "last_total_tokens", "")

		g.sendCommandResponse(msg, "Session reflection complete. Goodbye!")
		log.Printf("Session ended with reflection: %s", session.Key)
		return true
	}

	// Check for /reset command
	if text == "/reset" || text == "/new" || strings.HasPrefix(text, "/reset ") || strings.HasPrefix(text, "/new ") {
		log.Printf("Processing /reset command for session: %s", session.Key)

		// SPAR reflection: fire reflection BEFORE clearing context
		if g.cognition.ReflectionEnabled() && session.MessageCount > 2 {
			reflCtx, reflCancel := context.WithTimeout(ctx, 5*time.Second)
			g.reflectHighConfidencePost(reflCtx, session)
			reflCancel()
			log.Printf("SPAR reflection: pre-reset reflection written for session %s", session.Key)
		}

		// Clear session messages
		if err := g.sessions.ClearSessionMessages(session.Key); err != nil {
			log.Printf("Error clearing session messages: %v", err)
			g.sendCommandResponse(msg, "❌ Failed to reset session. Please try again.")
			return true
		}

		// Clear persisted context usage so /context reflects the reset
		_ = g.sessions.SetSessionContext(session.Key, "last_prompt_tokens", "")
		_ = g.sessions.SetSessionContext(session.Key, "last_completion_tokens", "")
		_ = g.sessions.SetSessionContext(session.Key, "last_total_tokens", "")

		g.sendCommandResponse(msg, "✨ Session reset. Fresh start!")
		log.Printf("Session reset successfully: %s", session.Key)
		return true
	}

	// conduit-43vk: /topic and /home move this chat's topic pointer. Only
	// the owner principal's chat (handleIncomingMessage put it on ctx) gets
	// owner scope; any other chat acts on its own topics only (H1).
	topicCtx := ctx
	if principal.IsOwner(ctx) {
		topicCtx = withTopicOwnerAccess(ctx)
	}
	if reply, ok := g.topicCommand(topicCtx, msg.ChannelID, msg.UserID, text); ok {
		g.sendCommandResponse(msg, reply)
		return true
	}

	// Check for /status command
	if text == "/status" || strings.HasPrefix(text, "/status ") {
		g.handleStatusCommand(msg, session)
		return true
	}

	// Check for /help or /commands
	if text == "/help" || text == "/commands" || strings.HasPrefix(text, "/help ") {
		g.handleHelpCommand(msg)
		return true
	}

	// Check for /model command
	if text == "/model" || strings.HasPrefix(text, "/model ") {
		g.handleModelCommand(msg, text, session)
		return true
	}

	// Check for /provider command
	if text == "/provider" || strings.HasPrefix(text, "/provider ") {
		g.handleProviderCommand(msg, text, session)
		return true
	}

	// Check for /context command
	if text == "/context" || strings.HasPrefix(text, "/context ") {
		g.sendCommandResponse(msg, formatContextUsage(g.sessionAsRun(session), g.ai.DefaultModel()))
		return true
	}

	// Check for /cost command
	if text == "/cost" || strings.HasPrefix(text, "/cost ") {
		g.sendCommandResponse(msg, formatCostResponse(session, g.ai.GetUsageTracker()))
		return true
	}

	// Check for /stop command
	if target := stopTarget(text); target != "" && strings.HasPrefix(text, "/stop ") {
		// One sub-agent of this session, by label or session key.
		resp, stopped := stopSubAgentResponse(g.turns(), session.Key, target)
		if stopped {
			g.sendCommandResponse(msg, "🛑 "+resp)
		} else {
			g.sendCommandResponse(msg, "ℹ️ "+resp)
		}
		return true
	}
	if text == "/stop" {
		// conduit-31jg.23: cancels the RUNNING turn and drops turns queued
		// behind it (see TurnRunner.Stop).
		resp, stopped := stopResponse(g.turns().StopTree(session.Key)) // conduit-31jg.84: + sub-agents
		if stopped {
			g.sendCommandResponse(msg, "🛑 "+resp)
			log.Printf("Cancelled active request for session: %s", session.Key)
		} else {
			g.sendCommandResponse(msg, "ℹ️ "+resp)
		}
		return true
	}

	// Check for /tell command
	if text == "/tell" || strings.HasPrefix(text, "/tell ") {
		g.sendCommandResponse(msg, tellSubAgentResponse(g.turns(), session.Key, text))
		return true
	}

	// Check for /ring command
	if text == "/ring" || strings.HasPrefix(text, "/ring ") {
		g.handleRingCommand(msg, text)
		return true
	}

	// Check for /compact command
	if text == "/compact" || strings.HasPrefix(text, "/compact ") {
		g.handleCompactCommand(ctx, msg, session)
		return true
	}

	return false
}

// handleStatusCommand shows session status
func (g *Gateway) handleStatusCommand(msg *protocol.IncomingMessage, session *sessions.Session) {
	// Get message count for this session
	messages, _ := g.sessions.GetMessages(session.Key, 1000)
	msgCount := len(messages)

	currentModel := session.Context["model"]
	if currentModel == "" {
		currentModel = "sonnet (default)"
	}

	currentProvider := session.Context["provider"]
	if currentProvider == "" {
		currentProvider = "default"
	}

	// Build status message
	status := fmt.Sprintf("*Session Status*\n\n"+
		"*Session:* %s\n"+
		"*Messages:* %d\n"+
		"*Channel:* %s\n"+
		"*Model:* %s\n"+
		"*Provider:* %s\n\n"+
		"_Go Gateway %s_",
		session.Key,
		msgCount,
		msg.ChannelID,
		currentModel,
		currentProvider,
		version.Info(),
	)
	// conduit-43vk: which topic this chat is in (home output is unchanged).
	if isTopicSessionKey(session.Key) {
		status += "\n" + g.topicStateLine(topicScope{owner: true, channelID: msg.ChannelID, userID: msg.UserID})
	}
	// no-anthropic-routing: providers kept in config but never routed to.
	if names := nonRoutableProviders(g.ai); len(names) > 0 {
		status += "\n\n*Not routed (routable=false):* " + strings.Join(names, ", ")
	}
	// conduit-2six: surface scheduled jobs on a failure streak.
	if failing := g.failingJobsSummary(); failing != "" {
		status += "\n\n*Failing jobs (consecutive failures):* " + failing
	}

	g.sendCommandResponse(msg, status)
}

// handleHelpCommand shows available commands
func (g *Gateway) handleHelpCommand(msg *protocol.IncomingMessage) {
	help := `*Available Commands*

/reset - Clear conversation history
/goodbye - End session with reflection
/end - Alias for /goodbye
/status - Show session info
/help - Show this message
/model - View/switch model (use /model reset to clear override)
/provider - View/switch provider
/context - Show context window usage
/cost - Show detailed cost breakdown
/compact - Compact context by summarizing older messages
/stop - Stop current operation
/stop <label> - Stop one sub-agent
/ring - Show debug ring buffer activity
/topic - List topics; /topic <slug> switches (creates if new)
/topic park|close <slug> - Summarize and park / archive a topic
/topic rename <slug> <new> - Rename a topic
/topic persona <slug> [text] - Set or clear a topic persona
/topic stitch <from> <to> - Hand one topic's summary to another
/home - Back to the main session (alias: /topic home)

_Conduit Go Gateway_`

	g.sendCommandResponse(msg, help)
}

// handleRingCommand shows debug ring buffer contents
func (g *Gateway) handleRingCommand(msg *protocol.IncomingMessage, text string) {
	if g.ringBuffer == nil {
		g.sendCommandResponse(msg, "❌ Debug ring buffer not available")
		return
	}

	parts := strings.Fields(text)

	// Parse action and limit
	action := "dump"
	limit := 20
	if len(parts) > 1 {
		switch parts[1] {
		case "clear":
			action = "clear"
		case "status":
			action = "status"
		default:
			// Try to parse as a number (limit)
			if n, err := strconv.Atoi(parts[1]); err == nil && n > 0 {
				limit = n
				if limit > 100 {
					limit = 100
				}
			}
		}
	}
	if len(parts) > 2 {
		if n, err := strconv.Atoi(parts[2]); err == nil && n > 0 {
			limit = n
			if limit > 100 {
				limit = 100
			}
		}
	}

	switch action {
	case "clear":
		count := g.ringBuffer.Len()
		g.ringBuffer.Clear()
		g.sendCommandResponse(msg, fmt.Sprintf("🧹 Ring buffer cleared (%d entries removed)", count))

	case "status":
		g.sendCommandResponse(msg, fmt.Sprintf("📊 Ring buffer: %d entries (capacity: %d)",
			g.ringBuffer.Len(), debuglog.DefaultCapacity))

	default: // dump
		entries := g.ringBuffer.Last(limit)
		if len(entries) == 0 {
			g.sendCommandResponse(msg, "📭 Ring buffer is empty")
			return
		}

		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("🔍 *Debug Ring Buffer* (%d entries)\n\n", len(entries)))

		for _, e := range entries {
			ts := e.Timestamp.Format("15:04:05")
			switch e.Type {
			case debuglog.EntryToolStart:
				sb.WriteString(fmt.Sprintf("`%s` ▶ *%s*\n", ts, e.ToolName))
			case debuglog.EntryToolComplete:
				sb.WriteString(fmt.Sprintf("`%s` ✓ *%s* (%s)\n", ts, e.ToolName, e.Duration))
			case debuglog.EntryToolError:
				sb.WriteString(fmt.Sprintf("`%s` ✗ *%s* ERROR\n", ts, e.ToolName))
			case debuglog.EntryThinking:
				sb.WriteString(fmt.Sprintf("`%s` 💭 thinking...\n", ts))
			case debuglog.EntryLLMRequest:
				sb.WriteString(fmt.Sprintf("`%s` → LLM request (depth %s, %s msgs)\n", ts, e.Meta["depth"], e.Meta["messages"]))
			case debuglog.EntryLLMResponse:
				if e.Error != "" {
					sb.WriteString(fmt.Sprintf("`%s` ← LLM ERROR (%s)\n", ts, e.Duration))
				} else {
					sb.WriteString(fmt.Sprintf("`%s` ← LLM response (%s, %s tool calls)\n", ts, e.Duration, e.Meta["tool_calls"]))
				}
			}
		}

		sb.WriteString("\n_Use /ring clear to reset_")
		g.sendCommandResponse(msg, sb.String())
	}
}

// handleCompactCommand manually triggers context compaction for the session
func (g *Gateway) handleCompactCommand(ctx context.Context, msg *protocol.IncomingMessage, session *sessions.Session) {
	if g.compactionEngine == nil {
		g.sendCommandResponse(msg, "Context compaction is not configured. Enable it in the AI config.")
		return
	}

	result, err := g.compactionEngine.Compact(ctx, session)
	if err != nil {
		g.sendCommandResponse(msg, fmt.Sprintf("Compaction failed: %v", err))
		return
	}

	if result == nil {
		g.sendCommandResponse(msg, "No compaction needed (not enough messages to compact).")
		return
	}

	g.sendCommandResponse(msg, fmt.Sprintf("Compacted %d messages into summary + %d recent messages.", result.SummarizedCount, result.KeptCount))
}

// getModelAliases returns the configured model aliases, falling back to defaults
// if the config has none.
func (g *Gateway) getModelAliases() map[string]string {
	if a := g.currentConfig().AI.ModelAliases; len(a) > 0 {
		return a
	}
	return config.DefaultModelAliases()
}

// formatAliasKeys returns a comma-separated list of alias names from the map.
func formatAliasKeys(aliases map[string]string) string {
	keys := make([]string, 0, len(aliases))
	for k := range aliases {
		keys = append(keys, k)
	}
	return strings.Join(keys, ", ")
}

// formatAliasDisplayWithProvider returns a multi-line display string of aliases,
// their targets, and the resolved provider for each.
func (g *Gateway) formatAliasDisplayWithProvider(aliases map[string]string, prefix, arrow string) string {
	var lines []string
	for alias, model := range aliases {
		display := model
		if display == "" {
			display = "reset to default"
		}
		lines = append(lines, fmt.Sprintf("%s%s %s %s (%s)", prefix, alias, arrow, display, aliasProviderLabel(g.ai, model)))
	}
	return strings.Join(lines, "\n")
}

// handleProviderCommand handles provider switching
func (g *Gateway) handleProviderCommand(msg *protocol.IncomingMessage, text string, session *sessions.Session) {
	parts := strings.Fields(text)

	currentProvider := session.Context["provider"]
	if currentProvider == "" {
		currentProvider = g.ai.DefaultProviderName() + " (default)"
	}

	if len(parts) == 1 {
		// List providers
		providers := g.ai.ListProviders()
		var lines []string
		for _, p := range providers {
			lines = append(lines, fmt.Sprintf("• *%s* — %s (model: %s)%s", p.Name, p.Type, p.DefaultModel, routableSuffix(p)))
		}
		response := fmt.Sprintf("🔌 *Current Provider*\n\n*Active:* %s\n\n*Available providers:*\n%s\n\nUse /provider <name> to switch.", currentProvider, strings.Join(lines, "\n"))
		g.sendCommandResponse(msg, response)
		return
	}

	requested := parts[1]
	meta, exists := g.ai.GetProviderMeta(requested)
	if !exists {
		providers := g.ai.ListProviders()
		var names []string
		for _, p := range providers {
			names = append(names, p.Name)
		}
		g.sendCommandResponse(msg, fmt.Sprintf("❌ Unknown provider: %s\n\nAvailable: %s", requested, strings.Join(names, ", ")))
		return
	}
	if err := g.ai.CheckRoutable(requested, ""); err != nil { // no-anthropic-routing
		g.sendCommandResponse(msg, fmt.Sprintf("❌ %v", err))
		return
	}

	if err := g.sessions.SetSessionContext(session.Key, "provider", requested); err != nil {
		g.sendCommandResponse(msg, fmt.Sprintf("❌ Failed to switch provider: %v", err))
		return
	}
	if session.Context == nil {
		session.Context = make(map[string]string)
	}
	session.Context["provider"] = requested

	// Also switch the model to the new provider's default so we don't send
	// an incompatible model name (e.g. a Claude model to Ollama).
	if meta.DefaultModel != "" {
		_ = g.sessions.SetSessionContext(session.Key, "model", meta.DefaultModel)
		session.Context["model"] = meta.DefaultModel
	}

	g.sendCommandResponse(msg, fmt.Sprintf("✅ Switched to provider *%s* (%s, model: %s)", meta.Name, meta.Type, meta.DefaultModel))
}

// handleModelCommand handles model switching
func (g *Gateway) handleModelCommand(msg *protocol.IncomingMessage, text string, session *sessions.Session) {
	parts := strings.Fields(text)

	// Get current model from session
	currentModel := session.Context["model"]
	if currentModel == "" {
		currentModel = "sonnet (default)"
	}

	aliases := g.getModelAliases()

	if len(parts) == 1 {
		// Just /model - show current and list available with provider info
		currentProvider := session.Context["provider"]
		if currentProvider == "" {
			currentProvider = g.ai.DefaultProviderName()
		}
		aliasDisplay := g.formatAliasDisplayWithProvider(aliases, "• ", " → ")
		response := fmt.Sprintf("🤖 *Current Model*\n\n*Active:* %s\n*Provider:* %s\n\n*Available aliases:*\n%s\n\nUse /model <alias> to switch.", currentModel, currentProvider, aliasDisplay)
		g.sendCommandResponse(msg, response)
		return
	}

	// Model switch requested
	requested := strings.ToLower(parts[1])

	// Handle reset/default to clear the override
	if requested == "reset" || requested == "default" {
		// Clear model override by setting to empty string
		if err := g.sessions.SetSessionContext(session.Key, "model", ""); err != nil {
			g.sendCommandResponse(msg, fmt.Sprintf("Failed to reset model: %v", err))
			return
		}
		if session.Context == nil {
			session.Context = make(map[string]string)
		}
		session.Context["model"] = ""

		// Also clear the provider override
		_ = g.sessions.SetSessionContext(session.Key, "provider", "")
		session.Context["provider"] = ""

		g.sendCommandResponse(msg, "Model reset to default (sonnet)")
		return
	}

	// setModelAndResolveProvider stores the model in session context,
	// auto-resolves the provider, and returns the resolved provider name.
	setModelAndResolveProvider := func(model string) (string, error) {
		if err := checkModelRoutable(g.ai, model); err != nil { // no-anthropic-routing
			return "", err
		}
		if err := g.sessions.SetSessionContext(session.Key, "model", model); err != nil {
			return "", err
		}
		if session.Context == nil {
			session.Context = make(map[string]string)
		}
		session.Context["model"] = model

		resolvedProvider := g.ai.ResolveProviderForModel(model)
		if resolvedProvider != "" {
			_ = g.sessions.SetSessionContext(session.Key, "provider", resolvedProvider)
			session.Context["provider"] = resolvedProvider
		}
		return resolvedProvider, nil
	}

	// Check if it's a known alias
	if fullModel, exists := aliases[requested]; exists {
		resolvedProvider, err := setModelAndResolveProvider(fullModel)
		if err != nil {
			g.sendCommandResponse(msg, fmt.Sprintf("❌ Failed to switch model: %v", err))
			return
		}

		if fullModel == "" {
			g.sendCommandResponse(msg, "✅ Switched to *default* model (sonnet)")
		} else {
			providerSuffix := ""
			if resolvedProvider != "" {
				providerSuffix = " on " + resolvedProvider
			}
			g.sendCommandResponse(msg, fmt.Sprintf("✅ Switched to *%s* (%s)%s", requested, fullModel, providerSuffix))
		}
		return
	}

	// Accept any raw model name (full model name, contains /, or any string)
	if strings.Contains(requested, "/") || len(requested) > 3 {
		resolvedProvider, err := setModelAndResolveProvider(requested)
		if err != nil {
			g.sendCommandResponse(msg, fmt.Sprintf("❌ Failed to switch model: %v", err))
			return
		}

		providerSuffix := ""
		if resolvedProvider != "" {
			providerSuffix = " on " + resolvedProvider
		}
		g.sendCommandResponse(msg, fmt.Sprintf("✅ Switched to *%s*%s", requested, providerSuffix))
		return
	}

	// Unknown alias
	g.sendCommandResponse(msg, fmt.Sprintf("❌ Unknown model alias: %s\n\nAvailable: %s", requested, formatAliasKeys(aliases)))
}

// sendCommandResponse sends a simple response for command handling
func (g *Gateway) sendCommandResponse(msg *protocol.IncomingMessage, text string) {
	g.sendCommandResponseWith(msg, text, nil)
}

func (g *Gateway) sendCommandResponseWith(msg *protocol.IncomingMessage, text string, meta map[string]string) {
	outgoingMsg := &protocol.OutgoingMessage{
		BaseMessage: protocol.BaseMessage{
			Type:      protocol.TypeOutgoingMessage,
			ID:        fmt.Sprintf("cmd_%d", time.Now().UnixNano()),
			Timestamp: time.Now(),
		},
		ChannelID:  msg.ChannelID,
		SessionKey: msg.SessionKey,
		UserID:     msg.UserID,
		Text:       text,
		Metadata:   meta,
	}

	if err := g.channelManager.SendMessage(outgoingMsg); err != nil {
		log.Printf("Error sending command response: %v", err)
	}
}

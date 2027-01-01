package gateway

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"conduit/internal/ai"
	"conduit/internal/channels"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/sessions"
	"conduit/internal/tools"
	"conduit/internal/tools/types"
)

// SpawnSubAgent spawns a new sub-agent session (quiet mode, no announcements)
func (g *Gateway) SpawnSubAgent(ctx context.Context, task, agentId, model, label string, timeoutSeconds int) (string, error) {
	return g.SpawnSubAgentWithCallback(ctx, task, agentId, model, label, timeoutSeconds, "", "", false, nil)
}

// SpawnSubAgentWithSkills spawns a sub-agent with a filtered skill set
func (g *Gateway) SpawnSubAgentWithSkills(ctx context.Context, task, agentId, model, label string, timeoutSeconds int, skills []string) (string, error) {
	return g.SpawnSubAgentWithCallback(ctx, task, agentId, model, label, timeoutSeconds, "", "", false, skills)
}

// deriveSubAgentContext creates a sub-agent context from the gateway lifecycle context
// with the specified timeout, which time spent waiting for a busy model does
// not use up. Sub-agents outlive parent requests but respect gateway shutdown.
func deriveSubAgentContext(gatewayCtx context.Context, timeoutSeconds int) (context.Context, context.CancelFunc) {
	return ai.WithQueueTimeout(gatewayCtx, time.Duration(timeoutSeconds)*time.Second, ai.LiveQueueAllowance)
}

// SpawnSubAgentWithCallback spawns a sub-agent with optional result announcement and skill filtering
func (g *Gateway) SpawnSubAgentWithCallback(ctx context.Context, task, agentId, model, label string, timeoutSeconds int, parentChannelID, parentUserID string, announce bool, skills []string) (string, error) {
	return g.spawnSubAgent(ctx, task, agentId, model, label, timeoutSeconds, parentChannelID, parentUserID, announce, skills, nil)
}

// spawnSubAgent is SpawnSubAgentWithCallback plus an optional onDone, called
// once after the sub-agent's turn has finished and its result was routed. It
// is not called when the spawn itself returns an error (bd-39mx: the MQTT
// event engine uses it to free its concurrency slot).
func (g *Gateway) spawnSubAgent(ctx context.Context, task, agentId, model, label string, timeoutSeconds int, parentChannelID, parentUserID string, announce bool, skills []string, onDone func()) (string, error) {
	// Check if caller's context is already done (don't spawn if request was canceled)
	if ctx.Err() != nil {
		return "", fmt.Errorf("cannot spawn sub-agent: parent context already canceled")
	}
	// conduit-38cz: during the shutdown drain the runner would drop the
	// turn anyway; say so to the caller instead of spawning a dead session.
	if g.isDraining() {
		return "", fmt.Errorf("cannot spawn sub-agent: %w", errTurnDraining)
	}

	// Capture the parent session key now (before the goroutine), so we can wake it when done.
	parentSessionKey := types.RequestSessionKey(ctx)
	// The sub-agent acts for its parent turn's principal (system when the
	// spawner's context has none, e.g. an MQTT event rule).
	parentPrincipal, _ := principal.From(ctx)
	// Part of a person's turn, or of a job nobody waits for.
	background := ai.IsBackground(ctx)

	// Resolve model (explicit model wins; empty uses configured sub-agent
	// default, falling back to the gateway default). no-anthropic-routing:
	// refuse up front — before a session exists — when it resolves to a
	// routable=false provider; the router would refuse every turn anyway.
	modelToUse := g.getSubagentModel(model)
	if err := checkModelRoutable(g.ai, modelToUse); err != nil {
		return "", fmt.Errorf("cannot spawn sub-agent: %w", err)
	}

	// Create a unique session key for the sub-agent
	sessionKey := fmt.Sprintf("subagent_%d", time.Now().UnixNano())

	// Create the sub-agent session
	session, err := g.sessions.GetOrCreateSession("subagent", sessionKey)
	if err != nil {
		return "", fmt.Errorf("failed to create sub-agent session: %w", err)
	}

	// Capture parent's effective brain user ID for WM sharing (the bucket the
	// brain adapter scopes the parent's turn to). conduit-31jg.30
	parentBrainUID := effectiveBrainUserID(ctx)

	// Persist the resolved model with the skill filter: the TurnRunner
	// re-reads the session inside the turn lock and takes the model override
	// from its context (conduit-31jg.66).
	subContext := map[string]string{"model": modelToUse}
	if len(skills) > 0 {
		subContext[sessions.ContextSkillFilter] = strings.Join(skills, ",")
	}
	// conduit-38cz: persisted lineage (SessionStatus shows it; survives a
	// restart for inspection) and the label SessionsSend/SessionsCancel
	// resolve.
	subContext[ctxKeySubAgentStatus] = string(SubAgentRunning)
	if parentSessionKey != "" {
		subContext[ctxKeyParentSessionKey] = parentSessionKey
	}
	if label != "" {
		subContext["label"] = label
	}
	if err := g.sessions.SetSessionContextBatch(session.Key, subContext); err != nil {
		return "", fmt.Errorf("failed to configure sub-agent session: %w", err)
	}
	if session.Context == nil {
		session.Context = make(map[string]string)
	}
	for k, v := range subContext {
		session.Context[k] = v
	}

	spawn := subAgentSpawn{
		task:             task,
		parentSessionKey: parentSessionKey,
		parentChannelID:  parentChannelID,
		parentUserID:     parentUserID,
		announce:         announce,
	}

	// Use gateway lifecycle context, not request context.
	// Sub-agents are fire-and-forget - they should outlive the parent request.
	// Created (and registered) before the goroutine starts so a cancel or a
	// /stop cascade issued right after the spawn returns still reaches it
	// (conduit-38cz, conduit-31jg.84).
	subCtx, cancel := deriveSubAgentContext(g.lifecycleCtx(), timeoutSeconds)
	g.turns().RegisterSubAgent(SubAgentInfo{
		SessionKey:       session.Key,
		ParentSessionKey: parentSessionKey,
		Label:            label,
		Model:            modelToUse,
		Task:             turnPreview(task),
	}, cancel)
	g.notifySubAgentChange(parentSessionKey) // rich clients list a session's sub-agents

	// Run the sub-agent in a goroutine
	go func() {
		if onDone != nil {
			defer onDone()
		}
		defer cancel()

		// Own WM bucket + read-only fallback to the parent's WM. conduit-31jg.30
		subCtx = withSubAgentBrainScope(subCtx, parentBrainUID, session.Key)

		log.Printf("[SubAgent] Starting task: %s (session: %s, model: %s, announce: %v)", task, session.Key, modelToUse, announce)

		// conduit-31jg.66: run on the shared TurnRunner — task and result
		// persisted inside the turn lock, the turn registered in
		// ActiveRequests (/stop and the shutdown drain see it), usage/cost
		// (incl. SideCallLedger) and compaction like every other turn.
		// No channel/user: the sub-agent has no live human (conduit-31jg.43).
		sink := &subAgentTurnSink{g: g, sessionKey: session.Key}
		g.turns().Run(subCtx, TurnRequest{
			Session:              session,
			Text:                 task,
			NonInteractiveSource: "subagent",
			ParentSessionKey:     parentSessionKey,
			Background:           background,
			Principal:            parentPrincipal,
		}, sink)
		g.finishSubAgent(session.Key, spawn, sink.outcome)
	}()

	return session.Key, nil
}

// subAgentSpawn is what the spawn call captured for routing the result.
type subAgentSpawn struct {
	task             string
	parentSessionKey string
	parentChannelID  string
	parentUserID     string
	announce         bool
}

// subAgentOutcome is how a sub-agent turn ended: failed (err set) or
// completed with result (possibly silent/empty).
type subAgentOutcome struct {
	err    error
	result string
	// canceled: ended by SessionsCancel or a /stop cascade (conduit-38cz).
	canceled bool
	// work is the gateway's record of what a failed sub-agent did, and
	// untold what the owner sent it that it never read.
	work   string
	untold []string
}

// subAgentTurnSink keeps the sub-agent's custom failure / degenerate-reply
// routing on the TurnRunner (conduit-31jg.66). Finish runs inside the turn
// lock, so the "Error: …" row the sessions tools read is written in
// transcript order; the parent announcement and wake happen after the lock
// is released (finishSubAgent).
type subAgentTurnSink struct {
	g          *Gateway
	sessionKey string
	outcome    subAgentOutcome
}

func (s *subAgentTurnSink) Queued(context.Context)                         {}
func (s *subAgentTurnSink) Begin(context.Context) ai.StreamCallback        { return nil }
func (s *subAgentTurnSink) Progress(string)                                {}
func (s *subAgentTurnSink) ToolEvent(context.Context, tools.ToolEventInfo) {}

func (s *subAgentTurnSink) Finish(_ context.Context, res *TurnResult) {
	s.g.turns().subagents.setRun(s.sessionKey, res.Run)
	info, _ := s.g.turns().SubAgent(s.sessionKey)
	s.outcome.untold = s.g.turns().takeTold(s.sessionKey)
	switch {
	case (res.Cancelled || res.Dropped) && info.Status == SubAgentCanceled:
		// conduit-38cz: canceled by its parent, the owner or /stop.
		s.outcome.canceled = true
		s.outcome.err = fmt.Errorf("sub-agent canceled by %s", info.CanceledBy)
	case res.Dropped:
		s.outcome.err = fmt.Errorf("sub-agent did not start: %v", res.Err)
	case res.Cancelled && s.g.isDraining():
		// conduit-31jg.88: tell the parent (via finishSubAgent's failure
		// wake/transcript row) why; sub-agents get no restart notice.
		s.outcome.err = fmt.Errorf("sub-agent interrupted by gateway restart: %v", res.Err)
	case res.Cancelled:
		s.outcome.err = fmt.Errorf("sub-agent stopped: %v", res.Err)
	case res.Err != nil:
		s.outcome.err = res.Err
	case ai.IsEmptyResponseFallback(res.Raw):
		// bd-1k3o: a "successful" chain whose final answer is the
		// empty-guard fallback is a silent death, not a completion — the
		// model returned raw-empty twice and the guard substituted local
		// text (2026-09-04 RCA: sub-agent 6eb4bfe1 logged "Completed" while
		// delivering the fallback). Route it through the error path so the
		// parent gets WakeSourceSubAgentFailed instead of a fake result.
		s.outcome.err = fmt.Errorf("model returned empty responses (empty-guard fallback delivered); task not completed")
		log.Printf("[SubAgent] Degenerate final (empty-guard fallback) on %s — routing to failure: %v", s.sessionKey, s.outcome.err)
	default:
		// The runner already stored the reply (inside the lock).
		s.outcome.result = res.Raw
		return
	}
	s.outcome.work = res.Run.Record()
	// Store the error in the session for the manager to query.
	if _, err := s.g.sessions.AddMessage(s.sessionKey, "assistant", s.outcome.failure(), nil); err != nil {
		log.Printf("[SubAgent] Failed to store error for %s: %v", s.sessionKey, err)
	}
}

// finishSubAgent announces the sub-agent's outcome to the parent channel
// (when requested) and wakes the parent session.
func (g *Gateway) finishSubAgent(sessionKey string, sp subAgentSpawn, out subAgentOutcome) {
	status := SubAgentCompleted
	switch {
	case out.canceled:
		status = SubAgentCanceled
	case out.err != nil:
		status = SubAgentFailed
	}
	info, quiet, _ := g.turns().finishSubAgent(sessionKey, status)
	if info.Status != "" {
		status = info.Status
	}
	g.recordSubAgentEnd(sessionKey, status, info.CanceledBy)
	g.notifySubAgentChange(info.ParentSessionKey)

	// conduit-38cz: never wake a parent that is itself a canceled
	// sub-agent — the wake would start a fresh turn on it.
	if sp.parentSessionKey != "" && g.subAgentParentGone(sp.parentSessionKey) {
		log.Printf("[SubAgent] %s ended (%s); parent %s was canceled — not waking it", sessionKey, status, sp.parentSessionKey)
		return
	}

	if status == SubAgentCanceled {
		g.wakeParentCanceled(sessionKey, sp, info, quiet)
		return
	}

	if out.err != nil {
		log.Printf("[SubAgent] Error on %s: %v", sessionKey, out.err)
		errorMsg := out.failure() + out.untoldNote()
		// Announce failure if requested
		if sp.announce && sp.parentChannelID != "" && sp.parentUserID != "" {
			g.announceToParent(sp.parentSessionKey, sp.parentChannelID, sp.parentUserID, fmt.Sprintf("❌ Sub-agent failed: %v", out.err))
		}
		// Wake the parent session so it knows the sub-agent failed (even in silent mode)
		if g.subAgentParentMissing(sp.parentSessionKey) {
			announced := sp.announce && sp.parentChannelID != "" && sp.parentUserID != ""
			g.reportSubAgentDeadParent(sessionKey, sp, status, errorMsg, announced)
		} else if sp.parentSessionKey != "" {
			if wakeErr := g.sendToSessionWakeWithSource(context.Background(), sp.parentSessionKey, "", errorMsg, types.WakeSourceSubAgentFailed); wakeErr != nil {
				log.Printf("[SubAgent] Failed to wake parent session %s on error: %v", sp.parentSessionKey, wakeErr)
			}
		}
		return
	}

	log.Printf("[SubAgent] Completed: %s", sessionKey)
	result := out.result
	if result != "" && !channels.IsSilentResponse(result) {
		result += out.untoldNote()
	}

	// Did we (the spawn path) post the raw result directly to the channel?
	// This controls the wake_source tag we pass to the parent: if the human
	// already saw the text, the parent LLM can safely stay silent; otherwise
	// it must decide whether to surface the result.
	var announced bool

	// Announce result to channel if requested
	if sp.announce && sp.parentUserID != "" {
		if result != "" && !channels.IsSilentResponse(result) {
			announceText := result
			if len(announceText) > 3500 {
				announceText = announceText[:3500] + "\n\n_(truncated)_"
			}
			// Resolve the parent's current channel from its session rather
			// than relying on the captured parentChannelID snapshot — if the
			// parent reconnected on a new channel since spawn time, this picks
			// the live one.
			channelID := g.resolveAnnounceChannelID(sp.parentSessionKey, sp.parentChannelID)
			if channelID != "" {
				g.announceToParent(sp.parentSessionKey, channelID, sp.parentUserID, announceText)
				announced = true
			} else {
				log.Printf("[SubAgent] Cannot announce result for session %s: no live channel (captured=%q)",
					sp.parentSessionKey, sp.parentChannelID)
			}
		}
	}

	// Wake the parent session so it can process sub-agent output autonomously.
	// This works regardless of announce mode — the parent session always gets woken.
	if sp.parentSessionKey != "" && result != "" && !channels.IsSilentResponse(result) {
		if g.subAgentParentMissing(sp.parentSessionKey) {
			g.reportSubAgentDeadParent(sessionKey, sp, status, result, announced)
			return
		}
		wakeResult := result
		if len(wakeResult) > 3500 {
			wakeResult = wakeResult[:3500] + "\n\n_(truncated)_"
		}
		wakeSource := types.WakeSourceSubAgentSilent
		if announced {
			wakeSource = types.WakeSourceSubAgentAnnounced
		}
		if wakeErr := g.sendToSessionWakeWithSource(context.Background(), sp.parentSessionKey, "", wakeResult, wakeSource); wakeErr != nil {
			log.Printf("[SubAgent] Failed to wake parent session %s: %v", sp.parentSessionKey, wakeErr)
		}
	}
}

// reportSubAgentDeadParent replaces the parent wake when the parent session
// is gone (subAgentParentMissing): the wake would fail and drop the result.
// It WARNs with a preview of text (result or error) and, unless the human
// was already sent it (announced), posts a one-line notice to the channel
// and user captured at spawn. The full output stays in the sub-agent's
// own session transcript.
func (g *Gateway) reportSubAgentDeadParent(sessionKey string, sp subAgentSpawn, status SubAgentStatus, text string, announced bool) {
	preview := strings.Join(strings.Fields(text), " ")
	log.Printf("[SubAgent] WARN %s ended (%s) but parent session %s is gone; skipping wake. Output preserved in %s: %s",
		sessionKey, status, sp.parentSessionKey, sessionKey, truncateRunes(preview, 500))
	if announced || sp.parentChannelID == "" || sp.parentUserID == "" {
		return
	}
	g.announceToParent(sp.parentSessionKey, sp.parentChannelID, sp.parentUserID,
		fmt.Sprintf("⚠️ Sub-agent %s finished (%s) but its parent session is gone; result preserved in sub-agent session %s: %s",
			sessionKey, status, sessionKey, truncateRunes(preview, 200)))
}

// resolveAnnounceChannelID returns the parent session's current ChannelID if it
// can be read from the session store, falling back to the channel captured at
// spawn time. Empty string means we have no plausible destination and should
// skip the announce.
func (g *Gateway) resolveAnnounceChannelID(parentSessionKey, capturedChannelID string) string {
	if parentSessionKey != "" {
		if s, err := g.sessions.GetSession(parentSessionKey); err == nil && s != nil && s.ChannelID != "" {
			if capturedChannelID != "" && s.ChannelID != capturedChannelID {
				log.Printf("[SubAgent] Parent session %s channel shifted %q → %q since spawn; using live channel",
					parentSessionKey, capturedChannelID, s.ChannelID)
			}
			return s.ChannelID
		}
	}
	return capturedChannelID
}

// announceToParent sends a message back to the parent session. The text is
// tagged with the parent's topic slug when the parent lives in a topic
// session and the destination is that topic's own chat (see topicTag), so
// sub-agent announces read like every other message from that topic.
func (g *Gateway) announceToParent(parentSessionKey, channelID, userID, message string) {
	outgoingMsg := &protocol.OutgoingMessage{
		BaseMessage: protocol.BaseMessage{
			Type:      protocol.TypeOutgoingMessage,
			ID:        fmt.Sprintf("subagent_announce_%d", time.Now().UnixNano()),
			Timestamp: time.Now(),
		},
		ChannelID: channelID,
		UserID:    userID,
		Text:      g.topicTag(parentSessionKey, channelID, userID, message),
	}

	if err := g.channelManager.SendMessage(outgoingMsg); err != nil {
		log.Printf("[SubAgent] Failed to announce result: %v", err)
	}
}

// getSubagentModel resolves the model for a spawned sub-agent.
// Explicit model wins (alias-resolved). Otherwise, if AIConfig.SubagentDefaultModel
// is set it is used (alias-resolved), letting operators pin a cheaper default for
// sub-agents independently of the main-session gateway default. Empty/nil config
// falls back to the gateway default model.
func (g *Gateway) getSubagentModel(model string) string {
	if model != "" {
		if fullModel, exists := g.getModelAliases()[strings.ToLower(model)]; exists && fullModel != "" {
			return fullModel
		}
		return model
	}

	// conduit-rmho: currentConfig reflects live update_config changes.
	if cfg := g.currentConfig(); cfg != nil && cfg.AI.SubagentDefaultModel != "" {
		if fullModel, exists := g.getModelAliases()[strings.ToLower(cfg.AI.SubagentDefaultModel)]; exists && fullModel != "" {
			return fullModel
		}
		return cfg.AI.SubagentDefaultModel
	}

	return g.getDefaultModel()
}

// getDefaultModel returns the gateway's configured default model
func (g *Gateway) getDefaultModel() string {
	cfg := g.currentConfig() // conduit-rmho: live provider model changes
	if cfg == nil || len(cfg.AI.Providers) == 0 {
		// conduit-31jg.17: nothing configured → "" (provider default;
		// ai.ContextWindowForModel("") = DefaultContextWindow). No
		// hardcoded model literal.
		return ""
	}

	// Find the default provider
	defaultName := cfg.AI.DefaultProvider
	for _, provider := range cfg.AI.Providers {
		if provider.Name == defaultName {
			return provider.Model
		}
	}

	// Fall back to first provider's model
	return cfg.AI.Providers[0].Model
}

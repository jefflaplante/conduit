package tools

import (
	"context"
	"fmt"
	"log"
	"time"

	"conduit/internal/ai"
)

// turnState is the tool loop's per-turn state (conduit-31jg.37). One is built
// per HandleToolCallFlow call and advanced round by round; nothing in it
// outlives the turn. Before this bead every round was a recursive call that
// re-copied the whole history.
type turnState struct {
	provider ai.Provider
	// model, tools and maxTokens are copied into every round's request (the
	// loop never forwards any other GenerateRequest field).
	model     string
	tools     []ai.Tool
	maxTokens int

	// history is the turn's one conversation slice, appended to in place.
	// Every request gets a capacity-capped view of it (history[:n:n]), so
	// neither the loop's later appends nor anyone appending to a request's
	// Messages can write into a slot an earlier request still shows.
	history []ai.ChatMessage
	// resp is the reply whose tool calls the current round executes.
	resp       *ai.GenerateResponse
	depth      int
	chainStart time.Time
	budget     *turnBudget // trackers (budget.chain), usage, extensions, deep-chain telemetry

	// ledger is the gateway's record of every tool call of the turn, and
	// claimChallenged whether the reply was already sent back once for
	// reporting an action the ledger does not back (turn_ledger.go).
	ledger          []ai.ToolRecord
	claimChallenged bool

	// run keeps a multi-step turn on its task (run_control.go); nil when
	// the turn is not controlled.
	run *runControl
}

// request builds the round's provider request over the current history.
func (ts *turnState) request() *ai.GenerateRequest {
	n := len(ts.history)
	return &ai.GenerateRequest{
		Messages:  ts.history[:n:n],
		Model:     ts.model,
		Tools:     ts.tools,
		MaxTokens: ts.maxTokens,
	}
}

// advance carries the round's request history into the next round and makes
// resp the reply to execute. guidanceAt is the index of this round's
// ephemeral guidance message (-1 when none): it existed for this round trip
// only and is dropped (conduit-31jg.13). The request itself is
// never modified: its pointer may already be recorded by mocks/telemetry.
func (ts *turnState) advance(req *ai.GenerateRequest, guidanceAt int, resp *ai.GenerateResponse) {
	msgs := req.Messages
	switch {
	case guidanceAt >= 0:
		// The capped prefix makes append copy, so the guidance slot the
		// provider saw is never overwritten.
		ts.history = append(msgs[:guidanceAt:guidanceAt], msgs[guidanceAt+1:]...)
	case len(msgs) != len(ts.history):
		// Auto-continue appended to req.Messages (a fresh array). Cap it:
		// a view the provider saw may extend past its current length.
		ts.history = msgs[:len(msgs):len(msgs)]
	default:
		// Same contents as ts.history; keep its spare capacity.
	}
	ts.resp = resp
	ts.depth++
}

// HandleToolCallFlow runs the tool loop for one turn: execute the reply's
// tool calls, send the results back, and repeat until the model answers
// without tool calls, the chain hits maxChains, or the turn window closes.
func (e *ExecutionEngine) HandleToolCallFlow(
	ctx context.Context,
	provider ai.Provider,
	initialReq *ai.GenerateRequest,
	initialResp *ai.GenerateResponse,
) (*ConversationResponse, error) {
	log.Printf("[ExecutionEngine] HandleToolCallFlow called with %d tool calls", len(initialResp.ToolCalls))
	for i, tc := range initialResp.ToolCalls {
		log.Printf("[ExecutionEngine] Tool call %d: %s", i, tc.Name)
	}
	// conduit-31jg.13: fresh trackers per turn, on the turn budget and on
	// ctx into executeSingle.
	tb := newTurnBudget(time.Now())
	tb.chain = e.newChainState(ctx)
	// conduit-31jg.15: the router's first round trip (with its own guard
	// retries / auto-continues folded in) opens the turn's usage.
	tb.usage.Add(initialResp.Usage)
	e.recordLLMResponse(ctx, provider, initialReq.Model, "initial", 0, initialResp, nil, 0) // conduit-3kgo

	// The caller's slice is copied once, with room to grow, so appends
	// never write into the caller's backing array.
	history := make([]ai.ChatMessage, len(initialReq.Messages), len(initialReq.Messages)+16)
	copy(history, initialReq.Messages)
	ts := &turnState{
		provider:   provider,
		model:      initialReq.Model,
		tools:      initialReq.Tools,
		maxTokens:  initialReq.MaxTokens,
		history:    history,
		resp:       initialResp,
		chainStart: time.Now(),
		budget:     tb,
		// The router challenges a first reply without tool calls itself.
		claimChallenged: ai.ClaimChallenged(ctx),
	}
	limit := e.maxChainsFor(ctx)
	ts.run = newRunControl(ctx, initialReq.Tools, limit, limit < e.maxChains)
	tb.run = ts.run
	return e.runToolLoop(withChainState(ctx, tb.chain), ts)
}

// runToolLoop executes rounds until the chain ends. conduit-31jg.37.
func (e *ExecutionEngine) runToolLoop(ctx context.Context, ts *turnState) (*ConversationResponse, error) {
	tb := ts.budget
	for {
		depth := ts.depth

		// conduit-1z6d + adaptive extension: enforce the turn window.
		// Productive coding chains get bounded extensions (each announced);
		// everything else stops with a user-visible timeout — never a silent
		// end.
		if stop := e.checkTurnWindow(ctx, ts.chainStart, tb, depth); stop != nil {
			if ts.run != nil {
				return e.windDown(ctx, ts, "the time limit"), nil
			}
			if stop.Usage == nil {
				stop.Usage = tb.usageSnapshot() // conduit-31jg.15
			}
			stop.Ledger = ts.ledger
			return stop, nil
		}

		// Prevent infinite tool chains
		if ts.run != nil {
			if reason := ts.run.breaker(ctx, depth); reason != "" {
				return e.windDown(ctx, ts, reason), nil
			}
		} else if limit := e.maxChainsFor(ctx); depth >= limit {
			return e.chainLimitResponse(ts, limit), nil
		}
		// A member whose spend reached a cap during this turn stops here.
		if msg := roundGuardStop(ctx); msg != "" {
			return &ConversationResponse{Content: msg, Usage: ts.budget.usageSnapshot(), Steps: depth + 1, ChainDepth: depth, Ledger: ts.ledger}, nil
		}

		e.logChainDepth(depth, tb) // conduit-8ba7 sunset: log-only telemetry

		// This round: the reply's tool calls, then their results.
		ts.history = append(ts.history, ai.ChatMessage{
			Role:      "assistant",
			Content:   ts.resp.Content,
			ToolCalls: ts.resp.ToolCalls,
			Reasoning: ts.resp.Reasoning,
		})
		roundStart := time.Now()
		toolResults, err := e.ExecuteToolCalls(ctx, ts.resp.ToolCalls)
		observeToolRound(ctx, depth, toolResults, err, time.Since(roundStart))
		if err != nil {
			return nil, fmt.Errorf("tool execution failed: %w", err)
		}

		// Turn budget: record this round's activity for extension eligibility.
		anySuccess := false
		for _, r := range toolResults {
			if r != nil && r.Error == nil && r.Result != nil && r.Result.Success {
				anySuccess = true
				break
			}
		}
		tb.markRound(ts.resp.ToolCalls, anySuccess, time.Now())
		ts.ledger = appendLedger(ts.ledger, toolResults)

		texts := make([]string, len(toolResults))
		for i, result := range toolResults {
			texts[i] = e.formatToolResultForAI(result)
		}
		if ts.run != nil {
			texts = ts.run.observe(depth, toolResults, texts)
		}
		for i, result := range toolResults {
			ts.history = append(ts.history, ai.ChatMessage{
				Role:       "tool",
				Content:    texts[i],
				ToolCallID: result.ToolCall.ID,
				// conduit-31jg.45: tell the model the call failed (tool_result.is_error).
				IsError: result.Error != nil || (result.Result != nil && !result.Result.Success),
			})
		}

		// conduit-5uw3: human messages that arrived mid-turn. Real user
		// messages (not Injected), kept in history for the rest of the turn,
		// and placed before the guidance so guidanceAt stays the last slot.
		// The Anthropic converter merges them into the tool_result message.
		for _, text := range takeSteering(ctx) {
			log.Printf("[ExecutionEngine] Folding mid-turn user message into the tool loop at depth %d (conduit-5uw3)", depth)
			ts.history = append(ts.history, ai.ChatMessage{Role: "user", Content: text})
		}

		// conduit-31jg.13: failure-pivot and circular-pattern guidance, once
		// per trigger, from this turn's trackers only. Sent as a USER-role
		// message after the tool results — not system-role — so providers
		// that hoist system messages (anthropic.go, openai.go) don't rewrite
		// the system prefix and bust the prompt cache. The Anthropic
		// converter puts it in the same user message as the tool_results,
		// after them (conduit-31jg.45). It is dropped again before the next
		// round (turnState.advance). The conduit-8ba7 progress reminder that
		// used to ride here was removed by the 2-week sunset review
		// (2026-09-30): deep chains keep log-only chain_depth telemetry
		// instead, at zero token cost.
		guidanceAt := -1
		guidance := tb.chain.takeGuidance()
		if more := ts.run.takeGuidance(); more != "" {
			if guidance == "" {
				guidance = loopGuidanceMarker + more
			} else {
				guidance += "\n\n" + more
			}
		}
		if guidance != "" {
			log.Printf("[ExecutionEngine] Injecting tool-loop guidance at depth %d (conduit-31jg.13)", depth)
			guidanceAt = len(ts.history)
			ts.history = append(ts.history, ai.ChatMessage{Role: "user", Content: guidance, Injected: true})
		}

		req := ts.request()
		resp, err := e.roundTrip(ctx, ts.provider, req, depth, tb)
		if err != nil {
			return nil, err
		}

		if len(resp.ToolCalls) == 0 {
			// A final reply goes back to the model when it reports an
			// action no call of the turn backs (once, with the ledger), or
			// when a controlled turn leaves work undone (finishGap). The
			// model may then make the calls (the loop goes on) or answer
			// again. The exchange stays in the turn's history.
			sentBack := false
			for {
				// A sub-agent's owner may have written while it was on
				// its last call: nothing runs after this turn to read it.
				if late := takeLateSteering(ctx); len(late) > 0 {
					ts.advance(req, guidanceAt, resp)
					ts.history = append(ts.history, ai.ChatMessage{Role: "assistant", Content: resp.Content, Reasoning: resp.Reasoning})
					for _, text := range late {
						ts.history = append(ts.history, ai.ChatMessage{Role: "user", Content: text})
					}
					req, guidanceAt = ts.request(), -1
					next, lerr := e.roundTrip(ctx, ts.provider, req, ts.depth, tb)
					if lerr != nil {
						return nil, lerr
					}
					if resp = next; len(resp.ToolCalls) > 0 {
						sentBack = true
						break
					}
					continue
				}
				challenge := ts.challengeFor(resp.Content)
				if challenge == "" {
					break
				}
				rejected := resp
				ts.advance(req, guidanceAt, resp) // settle history (drops the guidance slot)
				ts.history = append(ts.history,
					ai.ChatMessage{Role: "assistant", Content: rejected.Content, Reasoning: rejected.Reasoning},
					ai.ChatMessage{Role: "user", Content: challenge, Injected: true},
				)
				req, guidanceAt = ts.request(), -1
				next, cerr := e.roundTrip(ctx, ts.provider, req, ts.depth, tb)
				if cerr != nil {
					// Deliver the reply we have instead of failing a turn
					// whose tools ran.
					log.Printf("[ExecutionEngine] final check: the call failed (%v); delivering the reply as it was", cerr)
					break
				}
				resp = next
				if len(resp.ToolCalls) > 0 {
					sentBack = true
					break
				}
			}
			if sentBack {
				ts.advance(req, guidanceAt, resp)
				continue
			}
			depth = ts.depth
			// conduit-31jg.15: usage is the whole turn, not the last two calls.
			return &ConversationResponse{
				Content:     resp.Content,
				Usage:       tb.usageSnapshot(),
				Steps:       2 + depth, // Initial + final + any chained steps
				ToolResults: toolResults,
				ChainDepth:  depth,
				Ledger:      ts.ledger,
				Unverified:  ts.unverified(resp.Content),
			}, nil
		}
		ts.advance(req, guidanceAt, resp)
	}
}

// roundTrip sends one round's request: the provider call, the EmptyGuard
// retry/failover and the length auto-continue. Every billed call's usage is
// added to tb exactly once (GuardEmptyResponse and ContinueLengthTruncated
// each return the sum of the calls they made).
func (e *ExecutionEngine) roundTrip(ctx context.Context, provider ai.Provider, req *ai.GenerateRequest, depth int, tb *turnBudget) (*ai.GenerateResponse, error) {
	stopThinking := startThinkingIndicator(ctx, depth)
	e.recordLLMRequest(ctx, provider, req, depth) // conduit-3kgo
	rtStart := time.Now()
	// A streamed turn streams this round too (ai/turn_stream.go); the
	// thinking ticks stop at its first text. Only this call: the guards
	// below make theirs whole.
	callCtx := ctx
	if ts := ai.TurnStreamFrom(ctx); ts != nil {
		callCtx = ai.WithRoundStream(ctx, ts.Round(stopThinking))
	}
	resp, err := provider.GenerateResponse(callCtx, req)
	stopThinking()
	if err != nil {
		e.recordLLMResponse(ctx, provider, req.Model, "post_tools", depth, nil, err, time.Since(rtStart))
		return nil, fmt.Errorf("AI response after tool execution failed: %w", err)
	}

	// conduit-18vj: raw-empty round trips after tool execution were the proven
	// dead-turn mechanism (2026-09-03) — retry once, then a visible fallback.
	label := fmt.Sprintf("depth%d", depth)
	resp, err = ai.GuardEmptyResponse(ctx, provider, req, resp, err, label)
	if err != nil {
		e.recordLLMResponse(ctx, provider, req.Model, "post_tools", depth, nil, err, time.Since(rtStart))
		return nil, fmt.Errorf("AI response after tool execution failed: %w", err)
	}

	// conduit-1z6d: per-round-trip instrumentation — dead turns diagnosable
	// from the journal alone.
	log.Printf("[RoundTrip] phase=post-tools depth=%d model=%q duration=%s prompt_tokens=%d completion_tokens=%d content_bytes=%d tool_calls=%d",
		depth, req.Model, time.Since(rtStart).Round(time.Millisecond),
		resp.Usage.PromptTokens, resp.Usage.CompletionTokens,
		len(resp.Content), len(resp.ToolCalls))

	// bd-1k3o / conduit-31jg.51: length-truncation guard, shared with the
	// router's first round trip. A max_tokens-severed fragment is continued
	// (at most twice) instead of delivered as the answer; req.Messages grows
	// by each fragment + "continue" pair. When the continuation ends in tool
	// calls, Content stays the last fragment only — the earlier ones are
	// already in req.Messages, which becomes the next round's history. The
	// helper folds every continuation's usage into resp.Usage.
	resp = ai.ContinueLengthTruncated(ctx, provider, req, resp, label)
	tb.usage.Add(resp.Usage)                                                                           // conduit-31jg.15: this round's calls, exactly once
	e.recordLLMResponse(ctx, provider, req.Model, "post_tools", depth, resp, nil, time.Since(rtStart)) // conduit-3kgo
	return resp, nil
}

// chainLimitResponse is the reply when the chain reaches maxChains.
func (e *ExecutionEngine) chainLimitResponse(ts *turnState, limit int) *ConversationResponse {
	depth := ts.depth
	log.Printf("Tool chain depth limit reached: %d/%d", depth, limit)
	limitMessage := fmt.Sprintf(
		"%s\n\n**Tool chain limit reached (%d steps).** "+
			"I've completed %d tool operations but reached the maximum allowed chain length. "+
			"This prevents runaway tool usage while still allowing complex workflows. "+
			"If you need to continue, you can:\n"+
			"- Ask me to pick up where I left off with a more focused approach\n"+
			"- Break the task into smaller steps\n"+
			"- Increase the `max_tool_chains` setting in config.json if this limit is too restrictive",
		ts.resp.Content, limit, depth,
	)
	return &ConversationResponse{
		Content:    limitMessage,
		Usage:      ts.budget.usageSnapshot(), // conduit-31jg.15
		Steps:      depth + 1,
		ChainDepth: depth,
		Ledger:     ts.ledger,
	}
}

// deepDepthThreshold is the depth at which per-chain deep-chain telemetry
// starts (conduit-8ba7 sunset: log-only, nothing is injected anymore).
const deepDepthThreshold = 20

// logChainDepth emits the conduit-8ba7 deep-chain telemetry: at the first
// depth >= 20 in a chain, one first_deep line (replacing the old
// refocus_inject log so the deep-chain distribution stays measurable), and at
// depth milestones 30/40/50 a milestone line — exactly as before the sunset.
func (e *ExecutionEngine) logChainDepth(depth int, tb *turnBudget) {
	if depth >= deepDepthThreshold && !tb.deepLogged {
		tb.deepLogged = true
		log.Printf("[ExecutionEngine] operation=chain_depth first_deep=%d max=%d (conduit-8ba7)", depth, e.maxChains)
	}
	switch depth {
	case 30, 40, 50:
		log.Printf("[ExecutionEngine] operation=chain_depth milestone=%d max=%d (conduit-8ba7)", depth, e.maxChains)
	}
}

// maybeSendExtensionNotice delivers the extension announcement via the
// StatusUpdate tool so the user sees the turn is still alive. Best-effort:
// a failed notice never aborts the chain.
func (e *ExecutionEngine) maybeSendExtensionNotice(ctx context.Context, tb *turnBudget) {
	msg := extensionStatusMessage(tb, time.Now())
	if e.registry == nil {
		log.Printf("[TurnBudget] no registry; extension notice not sent: %s", msg)
		return
	}
	if _, err := e.registry.ExecuteTool(ctx, "StatusUpdate", map[string]interface{}{"message": msg}); err != nil {
		log.Printf("[TurnBudget] extension notice send failed (continuing): %v", err)
	}
}

// checkTurnWindow enforces the adaptive cap: grant an extension when eligible,
// otherwise terminate with the user-visible timeout message. Returns non-nil
// ConversationResponse when the chain must stop.
func (e *ExecutionEngine) checkTurnWindow(ctx context.Context, chainStart time.Time, tb *turnBudget, depth int) *ConversationResponse {
	now := time.Now()
	if _, pastWindow := watchdogTimeoutResponse(chainStart, tb.extensions); pastWindow {
		if ok, reason := tb.extensionEligible(now); ok {
			e.maybeSendExtensionNotice(ctx, tb)
			tb.extensions++
			if tb.run != nil {
				tb.run.extended()
			}
			log.Printf("[TurnBudget] extension %d/%d granted at depth %d (elapsed %s, %s)",
				tb.extensions, tb.maxExtensions(), depth, now.Sub(chainStart).Round(time.Second), reason)
		} else {
			log.Printf("[TurnBudget] chain cap exceeded at depth %d (elapsed %s, extensions used %d/%d, %s) — aborting with visible timeout (conduit-1z6d)",
				depth, now.Sub(chainStart).Round(time.Second), tb.extensions, turnMaxExtensions, reason)
			return &ConversationResponse{
				Content:    watchdogTerminalMessage(reason),
				Steps:      depth + 1,
				ChainDepth: depth,
			}
		}
	}
	return nil
}

// extractOriginalGoal removed with the conduit-8ba7 progress injection
// (2026-09-30 sunset review): nothing reads the original goal mid-chain
// anymore. Find the removal in git history if a future feature needs it.

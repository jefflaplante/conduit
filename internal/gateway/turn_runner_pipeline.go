package gateway

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"conduit/internal/ai"
	"conduit/internal/approval"
	"conduit/internal/channels"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/sessions"
	"conduit/internal/taskrun"
	"conduit/internal/tools"
	"conduit/internal/tools/types"
)

// resultRecorder lets Run return the result delivered to the sink without
// threading it through runLocked's many exits.
type resultRecorder struct {
	TurnSink
	res *TurnResult
}

func (rr *resultRecorder) Finish(ctx context.Context, res *TurnResult) {
	rr.res = res
	rr.TurnSink.Finish(ctx, res)
}

// userMsgStamp records the turn's user message ID on every result.
type userMsgStamp struct {
	TurnSink
	id string
}

func (u *userMsgStamp) Finish(ctx context.Context, res *TurnResult) {
	res.UserMessageID = u.id
	u.TurnSink.Finish(ctx, res)
}

// runLocked is the body of a turn; the caller holds the session turn lock.
// It returns an optional function to run after the lock is released.
func (r *TurnRunner) runLocked(ctx, parentCtx context.Context, req TurnRequest, sink TurnSink, ts *turnState) func() {
	session := req.Session
	key := session.Key
	ctx = withTurnID(ctx, ts.id)

	// Refresh the session: while this turn was queued the previous one may
	// have updated model/cost/warning context.
	if fresh, err := r.sessions.GetSession(key); err == nil && fresh != nil {
		session = fresh
	}
	// Multi-user phase 0: who this turn acts for, recorded on the session.
	turnP := r.turnPrincipal(session, req)
	r.noteTurnPrincipal(ts, turnP) // turn_runner_live.go
	ctx = principal.With(ctx, turnP)
	// Phase 1: a member's turn is checked against the registry and its
	// limits before anything is stored or sent to a model, and no turn
	// crosses between a member's session and anyone else's.
	// A member's turn may wait here for another turn of the same member.
	adm, admitErr := r.admitPrincipal(ctx, session, req, sink, ts.noticed)
	if admitErr != nil {
		sink.Finish(parentCtx, &TurnResult{Err: admitErr, Dropped: turnNeverRan(admitErr)})
		return nil
	}
	if adm.settle != nil {
		// Charges a member turn however it ends, panics included.
		defer adm.settle()
	}
	ctx, session, sink = adm.ctx, adm.session, adm.sink
	isMember := turnP.IsMember()

	// conduit-43vk: render the topic prefix before the user message bumps
	// updated_at, so "last activity" is the topic's previous exchange.
	var topicPrompt string
	if r.topicPrompt != nil {
		topicPrompt = r.topicPrompt(session)
	}
	if r.topicProfile != nil {
		session = r.topicProfile(session)
	}

	// 4a. Persist the user message inside the lock (conduit-31jg.22).
	userMsgID := req.PersistedUserMessageID
	if userMsgID == "" {
		storeText := req.StoreText
		if storeText == "" {
			storeText = req.Text
		}
		// A session deleted between resolve and this insert (retention)
		// is written back and the insert retried, never the message lost.
		back := &sessions.Session{Key: key, UserID: session.UserID, ChannelID: session.ChannelID, Context: map[string]string{}}
		if turnP.Valid() {
			back.Context[sessions.ContextPrincipal] = turnP.String()
		}
		m, err := r.sessions.AddMessageEnsureSession(back, "user", storeText, req.StoreMetadata)
		if err != nil {
			r.logger.Error("turn: error saving user message", "session_key", key, "error", err)
			sink.Finish(parentCtx, &TurnResult{Err: fmt.Errorf("save user message: %w", err)})
			return nil
		}
		userMsgID = m.ID
	}
	r.mu.Lock()
	ts.snap.UserMessageID = userMsgID // conduit-31jg.88
	r.mu.Unlock()
	ctx = ai.WithCurrentUserMessageID(ctx, userMsgID)
	sink = &userMsgStamp{TurnSink: sink, id: userMsgID}

	// 5a. SPAR reflection injection (interactive turns only).
	messageForAI := req.Text
	isFarewell, isBudgetReflect := false, false
	// Members: nothing is added to their message. After a goodbye their
	// conversation is noted by a job of its own (member_reflection.go).
	memberFarewell := isMember && req.Origin != nil && r.hooks != nil && !req.SkipReflection &&
		principal.MemoryEnabled(ctx, turnP) && r.hooks.IsFarewell(req.Text)
	if req.Origin != nil && r.hooks != nil && !req.SkipReflection && !isMember {
		if r.hooks.IsFarewell(req.Text) {
			isFarewell = true
			if p := r.hooks.ReflectionPrompt(); p != "" {
				messageForAI = req.Text + "\n\n[System: " + p + "]"
				// bd-8sib Path A: the state-distillation instruction rides
				// the farewell turn the model already answers — zero
				// marginal LLM calls.
				if addendum := r.hooks.StateDistillAddendum(); addendum != "" {
					messageForAI += "\n\n[System: " + addendum + "]"
					r.logger.Info("session state hook: state distillation riding farewell turn",
						"session_key", key, "channel_id", req.ChannelID)
				}
				r.logger.Info("SPAR reflection: farewell detected, injecting reflection prompt",
					"session_key", key, "channel_id", req.ChannelID)
			}
		} else if session.Context["reflection_context_budget_triggered"] == "true" {
			if p := r.hooks.ReflectionPrompt(); p != "" {
				messageForAI = req.Text + "\n\n[System: " + p + "]"
				isBudgetReflect = true
				if addendum := r.hooks.StateDistillAddendum(); addendum != "" {
					messageForAI += "\n\n[System: " + addendum + "]"
				}
				_ = r.sessions.SetSessionContextBatch(key, map[string]string{
					"reflection_context_budget_triggered": "",
				})
				r.logger.Info("SPAR reflection: context budget triggered, injecting reflection prompt",
					"session_key", key)
			}
		}
	}

	// Turn context.
	ctx = types.WithRequestContext(ctx, req.ChannelID, req.UserID, key)
	ctx = types.WithTopicPrompt(ctx, topicPrompt)
	switch {
	case isMember && r.memberDisplayPrompt != nil:
		// No owner-declared client tools or node types, no home screen.
		ctx = types.WithDisplayPrompt(ctx, r.memberDisplayPrompt(session))
	case !isMember && r.displayPrompt != nil:
		ctx = types.WithDisplayPrompt(ctx, r.displayPrompt(session))
	}
	// conduit-31jg.88: tools cap their timeout once a drain begins.
	ctx = types.WithDrainDeadline(ctx, r.drainDeadline)
	if req.Origin != nil {
		o := *req.Origin
		o.SessionKey = key
		o.TurnID = ts.id // a stopped turn's approvals are revoked
		if o.RequestText == "" {
			// conduit-25lt.2: approval prompts show what the human asked.
			// StoreText is what they typed when Text is an internal prompt.
			o.RequestText = req.StoreText
			if o.RequestText == "" {
				o.RequestText = req.Text
			}
		}
		ctx = approval.WithInteractiveOrigin(ctx, o) // conduit-31jg.43
	} else {
		ctx = approval.WithNonInteractive(ctx, req.NonInteractiveSource) // conduit-31jg.43
	}
	if len(req.Attachments) > 0 {
		ctx = ai.WithAttachments(ctx, req.Attachments)
	}
	ctx = tools.WithToolEventCallback(ctx, func(ev tools.ToolEventInfo) { sink.ToolEvent(ctx, ev) })
	// conduit-5uw3: always set, so a non-steerable turn never inherits an
	// outer turn's source.
	var steering tools.SteeringSource
	if r.canSteer(req) {
		steering = r.steeringSource(key, userMsgID)
	}
	// The turn's work: its task list, its steps, and what an earlier turn
	// left open (turn_runner_runs.go). A member's turn has none.
	var run *taskrun.Run
	endRun := func() {}
	if !isMember {
		run = taskrun.Load(session.Context[ctxKeyTaskRun])
		endRun = r.startRun(key, run)
		defer endRun()
		if req.ParentSessionKey != "" && steering == nil {
			steering = r.toldSource(key, userMsgID)
			ctx = tools.WithLateSteering(ctx)
		}
	}
	ctx = taskrun.With(ctx, run)
	ctx = tools.WithSteeringSource(ctx, steering)
	if req.Decorate != nil {
		ctx = req.Decorate(ctx)
	}
	// conduit-31jg.75: tool side calls (Image tool vision analysis) made
	// under this ctx are metered into this ledger and added to the turn cost.
	ctx, sideCalls := ai.WithSideCallLedger(ctx)
	// conduit-2xmt: side calls made at ingress (photo transcription) share
	// the same accounting — they are part of this turn's cost too.
	sideCalls.Add(req.IngestSideCalls)
	// Review M3: Shared and Relay note when this turn read other people's
	// text, so the reply can be marked in the transcript.
	ctx, untrusted := types.WithUntrustedSources(ctx)

	modelOverride := session.Context["model"]
	providerOverride := session.Context["provider"]

	// 4b. Generate.
	var conv ai.ConversationResponse
	var err error
	if onDelta := sink.Begin(ctx); onDelta != nil {
		conv, err = r.ai.GenerateResponseStreaming(ctx, session, messageForAI, providerOverride, modelOverride, onDelta)
	}
	if conv == nil && err == nil {
		conv, err = r.ai.GenerateResponseWithToolsAndProgress(ctx, session, messageForAI, providerOverride, modelOverride, sink.Progress)
	}

	endRun()
	res := &TurnResult{Run: run.Snapshot(), Response: conv, Model: modelOverride, SessionProvider: session.Context["provider"], sessionRead: true}
	if err != nil {
		if ctx.Err() == context.Canceled {
			r.logger.Debug("turn cancelled", "session_key", key)
			res.Cancelled = true
		}
		res.Err = err
		if !res.Cancelled {
			r.logger.Error("turn: error generating AI response", "session_key", key, "error", err)
		}
		// What the turn did is kept for the next one: no reply tells it.
		r.saveRun(key, session.Context[ctxKeyTaskRun], run.Save(true))
		sink.Finish(parentCtx, res)
		return nil
	}
	r.saveRun(key, session.Context[ctxKeyTaskRun], run.Save(false))

	// The model's own mark that it is waiting on the user comes off first:
	// it is a signal for clients, not text, so nothing downstream (the
	// silent check, the stored message, any channel, res.Raw) sees it.
	raw, awaiting := protocol.SplitAwaitingUser(conv.GetContent())
	res.Raw = raw
	res.Usage = conv.GetUsage()
	res.Empty = raw == ""
	res.Silent = !res.Empty && channels.IsSilentResponse(raw)
	res.AwaitingUser = awaiting && !res.Empty && !res.Silent
	content := raw

	// Claim check (ai/claim_check.go): a reply that still reports an action
	// no tool call of the turn did, after one challenge, is delivered and
	// stored with the gateway's note. The turn's tool record goes into the
	// stored reply's metadata below.
	ledgerRecs, unverified, ledgerKnown := ai.LedgerOf(conv)
	if unverified != "" && !res.Empty && !res.Silent {
		r.logger.Warn("turn: reply reports an action no tool call backs", "session_key", key, "tool_calls", len(ledgerRecs))
		content += ai.UnverifiedNote
	}

	// The accounting below is written with the reply (4c), in one
	// transaction.
	var pendingCtx map[string]string

	// 5b. Path-independent accounting: context warning, session cost,
	// auto-compaction (conduit-31jg.49 — previously WS-only).
	if u := res.Usage; u != nil {
		// conduit-31jg.17: size the context window by the model actually
		// used — the override, else the configured default (never a
		// hardcoded literal).
		modelUsed := modelOverride
		if modelUsed == "" {
			modelUsed = r.ai.DefaultModel()
		}
		batch := map[string]string{}
		if !res.Silent && !res.Empty {
			if w := contextWarningIfNeeded(session, u.Context(), modelUsed); w.Text != "" { // conduit-31jg.15: last-call context, not the turn sum
				content += w.Text
				batch[w.Key] = "true"
				// SPAR: trigger reflection on next message when context budget >= 80%
				if w.Key == "context_warned_80" && r.hooks != nil && r.hooks.ReflectionEnabled() && !isMember {
					batch["reflection_context_budget_triggered"] = "true"
				}
			}
		}
		// conduit-31jg.57: price through the gateway resolver (overrides,
		// provider-prefixed IDs, cache tokens). An unpriced model is counted
		// in session_unpriced_requests instead of silently adding $0.
		var priced bool
		res.RequestCost, priced = r.ai.TurnCost(providerOverride, modelOverride, *u)
		// conduit-31jg.75: plus side calls made by tools during the turn,
		// each already priced on its own provider + model by meterCall.
		if sc := sideCalls.Usage(); sc.PricedCalls+sc.UnpricedCalls > 0 {
			res.RequestCost += sc.CostUSD
			priced = priced && sc.UnpricedCalls == 0
		}
		prevCost, _ := strconv.ParseFloat(session.Context["session_total_cost"], 64)
		res.SessionCost = prevCost + res.RequestCost
		prevCount, _ := strconv.Atoi(session.Context["session_request_count"])
		batch["session_total_cost"] = fmt.Sprintf("%.6f", res.SessionCost)
		batch["session_request_count"] = strconv.Itoa(prevCount + 1)
		if !priced {
			prevUnpriced, _ := strconv.Atoi(session.Context["session_unpriced_requests"])
			batch["session_unpriced_requests"] = strconv.Itoa(prevUnpriced + 1)
		}
		pendingCtx = batch

		// A member's older messages are summarised beside them, never
		// deleted (member_summary.go); without memory they are only trimmed.
		if !isMember {
			r.maybeCompact(session, u.Context(), modelUsed)
		} else if r.compactor != nil && r.memberCompact != nil && principal.MemoryEnabled(ctx, turnP) &&
			r.compactor.ShouldCompact(u.Context(), modelUsed) {
			go r.memberCompact(turnP, key)
		}
	}

	// 4c. Persist the reply inside the lock (conduit-31jg.22).
	if !res.Silent && !res.Empty {
		res.Content = content
		stored := content
		if req.SanitizeStored {
			stored = channels.SanitizeOutgoingText(stored)
		}
		if stored != "" {
			// A reply written after reading household text is marked
			// (review M3): it may quote another person's words.
			var md map[string]string
			if src := untrusted.List(); len(src) > 0 {
				md = map[string]string{types.MetaUntrustedSources: strings.Join(src, ",")}
			}
			if ledgerKnown {
				md = sessions.WithToolLedger(md, ai.FormatLedger(ledgerRecs), unverified != "")
			}
			// One transaction for the reply and the turn's accounting.
			if m, aerr := r.sessions.AddMessageWithContext(key, "assistant", stored, md, pendingCtx); aerr != nil {
				r.logger.Error("turn: error saving AI message", "session_key", key, "error", aerr)
			} else {
				pendingCtx = nil
				if m != nil {
					res.ReplyMessageID = m.ID
				}
			}
		}
	}
	// No reply stored (silent, empty, or the insert failed): the
	// accounting is still written.
	if len(pendingCtx) > 0 {
		_ = r.sessions.SetSessionContextBatch(key, pendingCtx)
	}
	if res.Silent {
		r.logger.Debug("silent response detected, suppressing", "session_key", key, "response_chars", len(raw))
	} else if res.Empty {
		r.logger.Warn("empty response content, not delivering", "session_key", key)
	}

	// 6. Deliver while still holding the lock.
	sink.Finish(parentCtx, res)

	if memberFarewell && res.Delivered() {
		return func() {
			if updated, sErr := r.sessions.GetSession(key); sErr == nil {
				r.hooks.AfterReflection(parentCtx, updated)
			}
		}
	}
	if (isFarewell || isBudgetReflect) && res.Delivered() && r.hooks != nil {
		rawCopy := raw
		modelUsed := modelOverride
		return func() {
			if updated, sErr := r.sessions.GetSession(key); sErr == nil {
				r.hooks.AfterReflection(parentCtx, updated)
			}
			// bd-8sib Path A: extract the state JSON from the final reply
			// (appended alongside the reflection prompt) and write it.
			// Best-effort, after delivery — a failed write never surfaces.
			r.hooks.AfterStateDistill(parentCtx, key, rawCopy, modelUsed)
		}
	}
	return nil
}

// maybeCompact triggers asynchronous auto-compaction when the prompt is over
// the configured threshold. conduit-31jg.21 made Compact safe outside the
// turn lock (snapshotted IDs, one transaction, per-session in-flight guard).
func (r *TurnRunner) maybeCompact(session *sessions.Session, promptTokens int, model string) {
	if r.compactor == nil {
		return
	}
	// model is already resolved to the configured default by the caller;
	// "" means provider default (ai.DefaultContextWindow).
	if !r.compactor.ShouldCompact(promptTokens, model) {
		return
	}
	go func() {
		compactCtx, cancel := ai.WithQueueTimeout(ai.WithBackground(context.Background()), 60*time.Second, ai.BackgroundQueueAllowance)
		defer cancel()
		if _, err := r.compactor.Compact(compactCtx, session); errors.Is(err, ai.ErrCompactionInProgress) {
			r.logger.Info("auto-compact skipped: already in progress", "session_key", session.Key)
		} else if err != nil {
			r.logger.Warn("auto-compact failed", "session_key", session.Key, "error", err)
		}
	}()
}

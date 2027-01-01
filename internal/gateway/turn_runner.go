package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"conduit/internal/activity"
	"conduit/internal/ai"
	"conduit/internal/approval"
	"conduit/internal/logging"
	"conduit/internal/monitoring"
	"conduit/internal/principal"
	"conduit/internal/sessions"
	"conduit/internal/taskrun"
	"conduit/internal/tools"
)

// TurnRunner owns the conversational turn pipeline shared by every entry
// point (conduit-31jg.35): Telegram/channel ingress, WebSocket chat, the
// in-process TUI client, session wakes and the HTTP test endpoint. Before it
// existed each entry point carried its own copy of this sequence and they
// drifted (transcript ordering, /stop, compaction, reflection).
//
// Run, in order:
//
//  1. registers the turn as queued (cancellable by /stop) and, if the session
//     is busy, tells the sink (busy-ack);
//  2. acquires the per-session turn lock (ai.Router.AcquireTurn), giving up
//     if cancelled while queued;
//  3. registers the turn's cancel func as the session's RUNNING request
//     (ActiveRequests) — only the lock holder ever writes it, so /stop
//     always reaches the running turn (conduit-31jg.23);
//  4. persists the user message INSIDE the lock, then builds history and
//     calls the router through its lock-bypassing lease, and persists the
//     reply INSIDE the lock — so a queued turn sees the previous reply and the
//     transcript reads uA,aA,uB,aB (conduit-31jg.22);
//  5. applies context warnings, session cost, SPAR reflection injection and
//     the auto-compaction trigger for every entry point (conduit-31jg.49);
//  6. hands the result to the sink while still holding the lock, so
//     deliveries for consecutive turns cannot interleave.
//
// Token usage is recorded by the router (bd-27hs) from resp.Usage once per
// turn; the runner does not keep its own accumulator.
//
// Entry points (conduit-31jg.35, .66): Telegram/channel ingress, WebSocket
// chat and /goodbye, the in-process TUI client, session wakes, the HTTP test
// endpoint, sub-agents, and scheduler jobs (cron prompts and the heartbeat).
// Scheduler turns set TurnRequest.ScheduledJob; see its doc for how they
// interact with the shutdown drain.
//
// /stop semantics (see Stop): the running turn is cancelled AND every turn
// queued behind it for that session is dropped. Dropped turns never ran:
// their user message is not persisted and their sink only sees Finish with
// Dropped=true.
type TurnRunner struct {
	sessions  *sessions.Store
	ai        *ai.Router
	compactor turnCompactor
	// memberCompact summarises a member's long session beside its messages
	// (member_summary.go); nil = never.
	memberCompact func(p principal.Principal, sessionKey string)
	hooks         turnHooks
	active        activeTurnRegistry
	metrics       func() monitoring.MetricsCollectorInterface
	logger        *slog.Logger
	// draining, when set, reports gateway shutdown drain; queued turns are
	// dropped instead of started once it is true.
	draining func() bool
	// drainDeadline, when set, reports the shutdown drain deadline once
	// draining; attached to every turn ctx for the tool layer
	// (types.DrainDeadline, conduit-31jg.88).
	drainDeadline func() (time.Time, bool)
	// topicPrompt, when set, renders the topic prefix for a session's turn
	// ("" for home); it rides the turn ctx to prompt build (conduit-43vk).
	topicPrompt func(*sessions.Session) string
	// displayPrompt, when set, says which display surfaces (canvas, home
	// screen) are attached to a session right now ("" when none).
	displayPrompt func(*sessions.Session) string
	// memberDisplayPrompt is displayPrompt for a member's turn: canvas
	// lines only (multi-user phase 1). Unset, a member's turn gets none.
	memberDisplayPrompt func(*sessions.Session) string
	// topicProfile, when set, returns the session a turn builds its prompt
	// from with the topic's prompt profile applied (conduit-331g).
	topicProfile func(*sessions.Session) *sessions.Session
	// members, when set, admits and accounts member turns
	// (turn_runner_members.go). Unset, every member turn is refused.
	members turnMembers
	// busyChanged, when set, is told a session's turn started or ended
	// (thread sync shows busy in the thread list). Called synchronously
	// after the running-turn registry changed; it must not block.
	busyChanged func(sessionKey string)
	// threadGate, when set, may refuse a turn before it is queued (thread
	// sync: an archived thread's session is reopened first, or the turn
	// fails when it cannot be).
	threadGate func(sessionKey string) error
	// steerStored, when set, is told a folded message was stored (thread
	// sync Phase 3 mirrors it to the principal's other live connections).
	// Called inside the running turn; it must not block.
	steerStored func(sessionKey string, req TurnRequest, msgID string)
	// turnStopped, when set, is told a turn was cancelled (/stop,
	// interrupt, disconnect stop, shutdown): its pending approvals are
	// revoked (turn_runner_turnid.go). Called after the turn's Finish.
	turnStopped func(sessionKey, turnID string)
	// stopApprovals, when set, closes a turn's pending approvals at the
	// moment it is stopped, under r.mu (it must take no runner lock); the
	// returned func sends their notices once r.mu is released.
	stopApprovals func(turnID string) func()

	mu     sync.Mutex
	queued map[string][]*queuedTurn
	// scheduled maps the session key of each RUNNING scheduler-owned turn
	// to its job ID (conduit-31jg.66). Guarded by mu.
	scheduled map[string]string
	// inflight holds every queued or running turn; drainLog records the
	// turns that ended while the gateway was draining, with their outcome.
	// Both guarded by mu (conduit-31jg.88).
	inflight map[*turnState]struct{}
	drainLog []TurnSnapshot
	// steer holds the steering box of each running steerable turn
	// (conduit-5uw3). Guarded by mu.
	steer map[string]*steerBox
	// running names each session's running turn; stoppers records who
	// stopped a turn, by turn id (turn_runner_turnid.go). Guarded by mu.
	running  map[string]string
	stoppers map[string]string
	// stopCause marks turns stopped deliberately (/stop, interrupt, the
	// disconnect stop policy, the drain): only they lose their approvals.
	stopCause map[string]bool
	// finished keeps the last turns that ran (turn_runner_live.go).
	// Guarded by mu.
	finished []finishedTurn

	// subagents tracks parent→child sub-agent sessions for SessionsCancel
	// and the /stop cascade (conduit-38cz, conduit-31jg.84). Own lock.
	subagents *subAgentRegistry

	// runs is each session's running multi-step work, and told the
	// messages the owner sent a running sub-agent (turn_runner_runs.go).
	// Guarded by mu. runChanged, when set, is called at most about once a
	// second while a session's run moves.
	runs       map[string]*taskrun.Run
	told       map[string][]string
	runChanged func(sessionKey string)
}

// turnCompactor is the slice of *ai.CompactionEngine the runner uses.
type turnCompactor interface {
	ShouldCompact(promptTokens int, model string) bool
	Compact(ctx context.Context, session *sessions.Session) (*ai.CompactionResult, error)
}

// turnHooks are the optional gateway-level SPAR reflection hooks.
type turnHooks interface {
	// IsFarewell reports whether text should trigger a session reflection.
	IsFarewell(text string) bool
	// ReflectionPrompt returns the prompt to inject, "" when disabled.
	ReflectionPrompt() string
	// ReflectionEnabled reports whether context-budget reflection is armed.
	ReflectionEnabled() bool
	// AfterReflection writes session metrics after the model reflected.
	AfterReflection(ctx context.Context, session *sessions.Session)
	// StateDistillAddendum returns the bd-8sib Path A state-distillation
	// instruction to append to the farewell/reflection prompt ("" when the
	// session-state hook is disabled).
	StateDistillAddendum() string
	// AfterStateDistill extracts and writes the session state from the
	// final farewell reply (bd-8sib Path A post-turn step). Best-effort:
	// implementations log and swallow failures.
	AfterStateDistill(ctx context.Context, sessionKey, reply, model string)
}

// activeTurnRegistry points at the sessionKey → cancel map consulted by
// /stop and the shutdown drain. get is re-read on every access so tests (and
// owners) may swap the map.
type activeTurnRegistry struct {
	mu  *sync.RWMutex
	get func() map[string]context.CancelFunc
}

var (
	errTurnDraining = errors.New("gateway is shutting down")
	// errTurnPanicked wraps a panic recovered from the turn body (bd-ufx7).
	// Run converts the panic into a TurnResult error wrapping this sentinel,
	// so callers can distinguish a turn crash from a normal failure without
	// the panic escaping Run (which killed goroutine entry points or, on the
	// HTTP test endpoint, closed the connection with no response).
	errTurnPanicked = errors.New("turn panicked")
)

type queuedTurn struct {
	cancel context.CancelFunc
}

// TurnRequest describes one user (or wake) turn.
type TurnRequest struct {
	Session   *sessions.Session
	ChannelID string
	UserID    string

	// Text is the message as the sender wrote it. It is the base of the
	// model-facing text and the input to farewell detection.
	Text string
	// StoreText is the transcript form of the message ("" = Text), e.g. the
	// "[Photo] …" marker for attachments.
	StoreText     string
	StoreMetadata map[string]string
	// PersistedUserMessageID, when set, names a user row already in the
	// transcript (session wake: the inter-session message was delivered to
	// the mailbox earlier). The runner does not store a second copy.
	PersistedUserMessageID string
	Attachments            []ai.Attachment

	// IngestSideCalls carries the metered usage of provider side calls made
	// before the turn started (conduit-2xmt: ingress photo transcription) so
	// the pipeline folds them into the turn's cost and session_total_cost.
	// Nil (most turns) adds nothing.
	IngestSideCalls ai.Usage

	// Origin marks a live human turn (conduit-31jg.43). nil means the turn is
	// non-interactive, labelled NonInteractiveSource. SPAR reflection runs
	// only for interactive turns.
	Origin               *approval.Origin
	NonInteractiveSource string
	// Background marks a turn nobody is waiting for (a scheduled job, a
	// heartbeat, a wake, a background job's sub-agent): its model calls
	// give way to people's on a provider with a limit. The entry point says
	// so; the context the turn was started under does not count.
	Background bool

	// SanitizeStored stores the reply after channels.SanitizeOutgoingText
	// (WS/TUI); channel adapters store the raw reply (reply tags intact).
	SanitizeStored bool

	// Decorate adds path-specific values to the turn context (e.g. wake source).
	Decorate func(context.Context) context.Context

	// ScheduledJob names the scheduler job that owns this turn (cron prompt,
	// heartbeat; conduit-31jg.66). The turn is registered in ActiveRequests
	// like any other (visible to /stop and status), but:
	//   - the shutdown drain already counts it through the scheduler's
	//     running flag (conduit-31jg.77), so it does not count it again;
	//   - it may start while the gateway drains: the scheduler stopped
	//     starting new jobs, and a job already running is waited for within
	//     the drain budget and then interrupted by the scheduler, which
	//     records it as interrupted (heartbeat re-runs after restart).
	ScheduledJob string

	// SkipReflection disables SPAR farewell / context-budget prompt
	// injection for this turn (the /goodbye turn already is the reflection).
	SkipReflection bool

	// ParentSessionKey links a sub-agent turn to the session that spawned
	// it (TurnSnapshot, conduit-38cz).
	ParentSessionKey string

	// SteerScope opts a live human turn into mid-turn steering
	// (conduit-5uw3, turn_runner_steer.go). It names the delivery endpoint
	// (a channel chat + user, one WS connection, one TUI client): while the
	// turn runs, later messages with the same scope are folded into its tool
	// loop, and when it queues it may be folded into a running turn of the
	// same scope instead of running on its own. Same scope means the running
	// turn's reply reaches the client that sent the folded message. "" = not
	// steerable.
	SteerScope string

	// Live delivery (thread sync Phase 3, WebSocket only): the starting
	// connection's id and hello client name, and the chat request id. They
	// label mirrored frames and folded messages; "" elsewhere.
	ClientID, ClientName, RequestID string

	// Principal is who the turn acts for, resolved at ingress (token role,
	// Telegram pairing, TUI, scheduler, sub-agent parent), never from model
	// output or client fields. Zero means the entry point has no ingress of
	// its own (a wake): the session's recorded principal applies, and with
	// none recorded the turn is the system's. See turnPrincipal.
	Principal principal.Principal
}

// TurnResult is what the runner hands to TurnSink.Finish.
type TurnResult struct {
	// Content is the reply to deliver: model text plus any context-window
	// warning. Empty when Silent, Empty or on error.
	Content string
	// Raw is the model's final text as returned by the router.
	Raw string
	// Silent: the model chose not to reply (NO_REPLY / HEARTBEAT_OK).
	Silent bool
	// Empty: the model returned no text at all.
	Empty bool
	// AwaitingUser: the model ended its reply with the marker that says it
	// is waiting on the user (protocol.AwaitingUserMarker). The marker is
	// in neither Content nor Raw.
	AwaitingUser bool
	// Run is the work of the turn as it stood at the end (taskrun).
	Run taskrun.Snapshot

	Response    ai.ConversationResponse
	Usage       *ai.Usage
	Model       string
	RequestCost float64
	SessionCost float64
	// SessionProvider is the session's pinned provider ("" = none) as the
	// turn read it at its start, so a sink need not read the session
	// again; sessionRead says it was read.
	SessionProvider string
	sessionRead     bool

	Err error
	// Cancelled: the running turn was cancelled (/stop, shutdown).
	Cancelled bool
	// Dropped: cancelled while queued, for the session or for a member's
	// other turn; the turn never ran and its user message was not
	// persisted.
	Dropped bool
	// Steered: the message was folded into the session's running turn
	// (conduit-5uw3); that turn's reply answers it. Nothing to deliver.
	Steered bool

	// UserMessageID is the transcript row of this turn's user message
	// ("" when the turn was dropped or the message could not be stored).
	UserMessageID string
	// ReplyMessageID is the transcript row of the stored reply ("" when
	// nothing was stored: silent, empty, error, cancelled).
	ReplyMessageID string
}

// Delivered reports whether the result carries a reply for the user.
func (r *TurnResult) Delivered() bool {
	return r.Err == nil && !r.Cancelled && !r.Dropped && !r.Steered && !r.Silent && !r.Empty && r.Content != ""
}

// TurnSink adapts the runner to one entry point's output transport.
type TurnSink interface {
	// Queued is called before waiting when another turn holds the session.
	Queued(ctx context.Context)
	// Begin is called once the turn lock is held and the user message is
	// stored. Returning a non-nil callback selects the streaming router path;
	// nil selects the non-streaming path with Progress updates.
	Begin(ctx context.Context) ai.StreamCallback
	// Progress receives conversational status updates (non-streaming path).
	Progress(status string)
	// ToolEvent receives tool execution events.
	ToolEvent(ctx context.Context, ev tools.ToolEventInfo)
	// Finish receives the outcome. It runs while the turn lock is held
	// (except for Dropped turns, which never held it).
	Finish(ctx context.Context, res *TurnResult)
}

// NewTurnRunner builds a runner. compactor, hooks and metrics may be nil.
// When active.mu is nil the runner keeps its own registry.
func NewTurnRunner(store *sessions.Store, router *ai.Router, compactor turnCompactor, hooks turnHooks,
	active activeTurnRegistry, metrics func() monitoring.MetricsCollectorInterface, logger *slog.Logger) *TurnRunner {
	if active.mu == nil {
		m := make(map[string]context.CancelFunc)
		active = activeTurnRegistry{mu: &sync.RWMutex{}, get: func() map[string]context.CancelFunc { return m }}
	}
	if logger == nil {
		logger = slog.Default()
	}
	if metrics == nil {
		metrics = func() monitoring.MetricsCollectorInterface { return nil }
	}
	return &TurnRunner{
		sessions:  store,
		ai:        router,
		compactor: compactor,
		hooks:     hooks,
		active:    active,
		metrics:   metrics,
		logger:    logger,
		queued:    make(map[string][]*queuedTurn),
		scheduled: make(map[string]string),
		inflight:  make(map[*turnState]struct{}),
		steer:     make(map[string]*steerBox),
		running:   make(map[string]string),
		stoppers:  make(map[string]string),
		stopCause: make(map[string]bool),
		subagents: newSubAgentRegistry(),
		runs:      make(map[string]*taskrun.Run),
		told:      make(map[string][]string),
	}
}

// scheduledTurnKeys returns a snapshot of the running scheduler-owned turns
// (session key → job ID). The shutdown drain uses it to avoid counting
// those turns twice (conduit-31jg.66). Callers must not hold the
// ActiveRequests lock (lock order: r.mu before active.mu).
func (r *TurnRunner) scheduledTurnKeys() map[string]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]string, len(r.scheduled))
	for k, v := range r.scheduled {
		out[k] = v
	}
	return out
}

// Busy reports whether sessionKey has a running or queued turn.
func (r *TurnRunner) Busy(sessionKey string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.busyLocked(sessionKey)
}

// HasQueued reports whether a turn is waiting behind the session's running
// one.
func (r *TurnRunner) HasQueued(sessionKey string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.queued[sessionKey]) > 0
}

func (r *TurnRunner) busyLocked(sessionKey string) bool {
	if len(r.queued[sessionKey]) > 0 {
		return true
	}
	r.active.mu.RLock()
	_, running := r.active.get()[sessionKey]
	r.active.mu.RUnlock()
	return running
}

func (r *TurnRunner) removeQueued(key string, q *queuedTurn) {
	list := r.queued[key]
	for i, e := range list {
		if e == q {
			list = append(list[:i:i], list[i+1:]...)
			break
		}
	}
	if len(list) == 0 {
		delete(r.queued, key)
	} else {
		r.queued[key] = list
	}
}

func (r *TurnRunner) updateActiveMetric(n int) {
	if m := r.metrics(); m != nil {
		m.UpdateActiveRequests(n)
	}
}

// Run executes one turn. It blocks until the turn finished (or was dropped)
// and returns the same result the sink's Finish received.
//
// bd-ufx7: a panic inside the turn body is recovered and returned as a
// TurnResult whose Err wraps errTurnPanicked — it does not propagate to the
// caller. Sinks still see exactly one Finish with that result.
func (r *TurnRunner) Run(ctx context.Context, req TurnRequest, sink TurnSink) *TurnResult {
	rec := &resultRecorder{TurnSink: sink}
	key := req.Session.Key
	if r.ai == nil {
		rec.Finish(ctx, &TurnResult{Err: errors.New("AI router not configured")})
		return rec.res
	}

	if r.threadGate != nil {
		if err := r.threadGate(key); err != nil {
			rec.Finish(ctx, &TurnResult{Err: err})
			return rec.res
		}
	}

	// The turn's trace id (docs/performance.md): made here, where a message
	// becomes a turn, unless the caller's context already carries one (a
	// turn started from inside another turn stays in its trace). Everything
	// the turn does logs it, the call log records it and the WebSocket
	// stream_start carries it.
	if logging.TraceIDFromContext(ctx) == "" {
		ctx = logging.WithTraceID(ctx, logging.NewTraceID())
	}
	turnLog := logging.With(ctx, r.logger)
	accepted := time.Now()

	ctx = turnLane(ctx, req.Background, sink)

	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// 1. Queue registration + busy-ack. A busy session's running turn may
	// take the message mid-turn instead (conduit-5uw3): waitCtx ends the
	// lock wait once it did.
	q := &queuedTurn{cancel: cancel}
	ts := newTurnState(req) // conduit-31jg.88: visible to Snapshot/DrainReport
	waitCtx, wake := context.WithCancel(reqCtx)
	defer wake()
	var steer *steerEntry
	r.mu.Lock()
	busy := r.busyLocked(key)
	// A member's message folded into the running turn counts against the
	// member's turn rate like a turn of its own; over the rate it is not
	// offered and queues, and its own admission refuses it.
	if busy && (!req.Principal.IsMember() || r.admitSteer(req.Principal)) {
		if steer = r.offerSteerLocked(key, req); steer != nil {
			steer.wake = wake
		}
	}
	r.queued[key] = append(r.queued[key], q)
	r.inflight[ts] = struct{}{}
	r.mu.Unlock()
	if busy {
		qctx := reqCtx
		if steer != nil {
			qctx = withSteerOffered(reqCtx)
		}
		ts.noticed = true
		rec.Queued(qctx)
	}

	// 2. Per-session turn lock; a /stop while queued makes this return.
	lockedCtx, release, lockErr := r.ai.AcquireTurn(waitCtx, key)

	// 3. queued → running, atomically with respect to Stop.
	r.mu.Lock()
	r.removeQueued(key, q)
	if steer != nil && r.withdrawSteerLocked(key, steer) {
		// conduit-5uw3: the running turn took this message; it never runs.
		if lockErr == nil {
			release()
		}
		msgID := steer.msgID
		r.endTurnLocked(ts, TurnSteered)
		r.mu.Unlock()
		rec.Finish(ctx, &TurnResult{Steered: true, UserMessageID: msgID})
		return rec.res
	}
	if lockErr == nil && reqCtx.Err() != nil {
		// Stopped between acquiring the lock and this hand-off: still a
		// queued turn from /stop's point of view, so drop it.
		lockErr = reqCtx.Err()
		release()
	}
	if lockErr == nil && req.ScheduledJob == "" && r.draining != nil && r.draining() {
		// The shutdown drain cancels running turns via ActiveRequests; a
		// turn that was queued behind one must not start a fresh turn.
		// Scheduler turns are exempt: the scheduler owns their drain
		// (see TurnRequest.ScheduledJob).
		lockErr = errTurnDraining
		release()
	}
	running := 0
	if lockErr == nil {
		r.active.mu.Lock()
		r.active.get()[key] = cancel
		running = len(r.active.get())
		r.active.mu.Unlock()
		if req.ScheduledJob != "" {
			r.scheduled[key] = req.ScheduledJob
		}
		r.openSteerLocked(key, req) // conduit-5uw3
		r.running[key] = ts.id
		ts.snap.Running = true
		ts.ranAt = time.Now()
	} else {
		outcome := TurnStopped
		if errors.Is(lockErr, errTurnDraining) {
			outcome = TurnDropped
		}
		r.endTurnLocked(ts, outcome)
	}
	r.mu.Unlock()
	if lockErr != nil {
		turnLog.Info("turn dropped before it started", "session_key", key, "reason", lockErr)
		rec.Finish(ctx, &TurnResult{Dropped: true, Err: lockErr})
		return rec.res
	}
	r.updateActiveMetric(running)
	r.setTurnState(key, sessions.SessionStateProcessing, nil) // conduit-3kgo
	started := time.Now()
	turnLog.Info("turn started", "session_key", key, "kind", ts.snap.Kind,
		"queued_ms", started.Sub(accepted).Milliseconds())
	defer func() {
		turnLog.Info("turn finished", "session_key", key,
			"outcome", monitoring.OutcomeLabel.Values[turnOutcome(rec.res)],
			"duration_ms", time.Since(started).Milliseconds())
	}()

	var afterUnlock func()
	func() {
		completed := false
		// bd-ufx7: capture a panic in the turn body instead of letting it
		// unwind. Run's callers include goroutine entry points (channel
		// ingress, session wakes, sub-agents, scheduler jobs) where an
		// escaping panic killed the whole gateway process, and the HTTP test
		// endpoint where it hit net/http's per-connection recover — closing
		// the connection with no bytes written (curl 52). The deferred
		// cleanup below already handled the panic path for bookkeeping
		// (session state, turn registry, lock release); recovering here adds
		// the missing step: the panic becomes a TurnResult error wrapping
		// errTurnPanicked, which callers map to user-visible errors (the
		// HTTP handler answers 500 {code: turn_panic}). This is scoped to
		// the turn body — NOT a global middleware — so panics anywhere
		// else (HTTP handlers, goroutines outside Run) still crash loudly.
		//
		// Deferred AFTER the bookkeeping defer (below), so it runs FIRST:
		// Finish records the result, then the bookkeeping defer sees a
		// non-nil rec.res and reports Error state through the normal path.
		defer func() {
			if p := recover(); p != nil {
				r.logger.Error("turn: PANIC recovered in turn body",
					"session_key", key, "panic", p, "stack", string(debug.Stack()))
				rec.Finish(ctx, &TurnResult{
					Err:           fmt.Errorf("%w: %v", errTurnPanicked, p),
					UserMessageID: ts.snap.UserMessageID,
				})
			}
		}()
		defer func() {
			// Runs on panic too: never leave the session in Processing.
			r.endTurnState(key, rec.res, completed)
			outcome := TurnCompleted
			switch {
			case rec.res == nil:
			case rec.res.Cancelled, rec.res.Dropped && !errors.Is(rec.res.Err, errTurnDraining):
				outcome = TurnStopped
			case rec.res.Dropped: // drained while waiting for the member's other turn
				outcome = TurnDropped
			}
			r.mu.Lock()
			r.endTurnLocked(ts, outcome)
			r.recordFinishedLocked(ts, outcome, rec.res) // turn_runner_live.go
			delete(r.scheduled, key)
			r.closeSteerLocked(key) // conduit-5uw3
			if r.running[key] == ts.id {
				delete(r.running, key)
			}
			delete(r.stoppers, ts.id)
			stopped := r.stopCause[ts.id]
			delete(r.stopCause, ts.id)
			r.active.mu.Lock()
			delete(r.active.get(), key)
			n := len(r.active.get())
			r.active.mu.Unlock()
			r.mu.Unlock()
			r.updateActiveMetric(n)
			// Backstop: a deliberately stopped turn's approvals end before
			// the next turn can start (the stop already closed the ones
			// pending then; this catches one asked for while it unwound).
			// A deadline or a client going away is not a stop.
			if r.turnStopped != nil && stopped {
				r.turnStopped(key, ts.id)
			}
			release()
			if r.busyChanged != nil {
				r.busyChanged(key)
			}
		}()
		if r.busyChanged != nil {
			r.busyChanged(key) // inside the recovered body
		}
		// The turn's live record (`conduit top`): what runs under this
		// context is counted as its own.
		lockedCtx, ts.live = activity.Default().StartTurn(lockedCtx, ts.id, key)
		afterUnlock = r.runLocked(lockedCtx, ctx, req, rec, ts)
		completed = true
	}()
	if afterUnlock != nil {
		afterUnlock()
	}
	if rec.res == nil {
		rec.res = &TurnResult{}
	}
	return rec.res
}

package types

import (
	"context"
	"time"

	"conduit/internal/approval"
)

// Context key types for per-request values (replaces shared mutable fields).
type ctxKeyChannelID struct{}

type ctxKeyUserID struct{}

type ctxKeySessionKey struct{}

type ctxKeyWakeSource struct{}

// Wake source values attached to the context when a session is woken. Lets the
// agent system and tools tell a normal user message apart from a callback, and
// further tell announced sub-agent results (user already saw them) from silent
// ones (user hasn't — parent must decide whether to surface).
const (
	WakeSourceInterSession      = "inter_session"
	WakeSourceSubAgentCallback  = "sub_agent_callback"  // kept for backwards compatibility
	WakeSourceSubAgentAnnounced = "sub_agent_announced" // raw result already posted to channel
	WakeSourceSubAgentSilent    = "sub_agent_silent"    // raw result NOT posted; parent must decide
	WakeSourceSubAgentFailed    = "sub_agent_failed"    // sub-agent encountered an error
	WakeSourceSubAgentCanceled  = "sub_agent_canceled"  // sub-agent canceled via SessionsCancel (conduit-38cz)
	WakeSourceHeartbeat         = "heartbeat"
)

// WithRequestContext attaches per-request channel, user, and session info to ctx.
func WithRequestContext(ctx context.Context, channelID, userID, sessionKey string) context.Context {
	ctx = context.WithValue(ctx, ctxKeyChannelID{}, channelID)
	ctx = context.WithValue(ctx, ctxKeyUserID{}, userID)
	ctx = context.WithValue(ctx, ctxKeySessionKey{}, sessionKey)
	return ctx
}

// RequestChannelID returns the channel ID from ctx, or "" if unset.
func RequestChannelID(ctx context.Context) string {
	if v, ok := ctx.Value(ctxKeyChannelID{}).(string); ok {
		return v
	}
	return ""
}

// RequestUserID returns the user ID from ctx, or "" if unset.
func RequestUserID(ctx context.Context) string {
	if v, ok := ctx.Value(ctxKeyUserID{}).(string); ok {
		return v
	}
	return ""
}

// RequestSessionKey returns the session key from ctx, or "" if unset.
func RequestSessionKey(ctx context.Context) string {
	if v, ok := ctx.Value(ctxKeySessionKey{}).(string); ok {
		return v
	}
	return ""
}

// WithWakeSource attaches a wake-source tag to ctx (e.g. "sub_agent_callback").
// An empty source is a no-op so callers don't have to branch on it.
func WithWakeSource(ctx context.Context, source string) context.Context {
	if source == "" {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyWakeSource{}, source)
}

// WakeSource returns the wake-source tag from ctx, or "" if the request is not a wake.
func WakeSource(ctx context.Context) string {
	if v, ok := ctx.Value(ctxKeyWakeSource{}).(string); ok {
		return v
	}
	return ""
}

// WakeSourceRestartResume tags the wake that auto-resumes a turn interrupted
// by a gateway restart (conduit-31jg.88, restart_resume: "auto").
const WakeSourceRestartResume = "restart_resume"

type ctxKeyDrainDeadline struct{}

// WithDrainDeadline attaches fn, which reports the end of the gateway's
// shutdown drain once one has begun (ok=false while running normally). The
// TurnRunner sets it on every turn so tools can see a drain that starts
// mid-turn without importing the gateway (conduit-31jg.88).
func WithDrainDeadline(ctx context.Context, fn func() (time.Time, bool)) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyDrainDeadline{}, fn)
}

// DrainDeadline reports the shutdown drain deadline, if the gateway is
// draining. ok is false when not draining or when ctx carries no drain hook.
func DrainDeadline(ctx context.Context) (time.Time, bool) {
	if ctx == nil {
		return time.Time{}, false
	}
	fn, ok := ctx.Value(ctxKeyDrainDeadline{}).(func() (time.Time, bool))
	if !ok || fn == nil {
		return time.Time{}, false
	}
	return fn()
}

type ctxKeyTopicPrompt struct{}

// WithTopicPrompt attaches the topic prefix (stitched context, topic line,
// persona) the gateway renders for a topic session's turn (conduit-43vk).
// An empty prompt is a no-op, so home turns carry nothing.
func WithTopicPrompt(ctx context.Context, prompt string) context.Context {
	if prompt == "" {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyTopicPrompt{}, prompt)
}

// TopicPrompt returns the topic prefix from ctx, or "" for non-topic turns.
func TopicPrompt(ctx context.Context) string {
	if v, ok := ctx.Value(ctxKeyTopicPrompt{}).(string); ok {
		return v
	}
	return ""
}

type ctxKeyDisplayPrompt struct{}

// WithDisplayPrompt attaches a note saying that a rich client (a canvas,
// and perhaps the home screen) is showing this conversation right now. The
// gateway renders it per turn. An empty note is a no-op, so a turn nobody
// is watching on a canvas carries nothing and its prompt is unchanged.
func WithDisplayPrompt(ctx context.Context, prompt string) context.Context {
	if prompt == "" {
		return ctx
	}
	return context.WithValue(ctx, ctxKeyDisplayPrompt{}, prompt)
}

// DisplayPrompt returns the display note from ctx, or "" when no rich
// client is attached to the conversation.
func DisplayPrompt(ctx context.Context) string {
	if v, ok := ctx.Value(ctxKeyDisplayPrompt{}).(string); ok {
		return v
	}
	return ""
}

// LiveTurn reports whether a person is in this turn now: an interactive
// origin that is neither a wake (sub-agent results, scheduled wakes) nor a
// turn resumed after a restart. Turns without one (cron, heartbeat, wakes,
// resumes and their sub-agents) act with nobody watching.
func LiveTurn(ctx context.Context) bool {
	o, ok := approval.OriginFrom(ctx)
	if !ok || !o.Interactive || o.Source == WakeSourceRestartResume {
		return false
	}
	return WakeSource(ctx) == ""
}

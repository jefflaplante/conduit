package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"conduit/internal/ai"
	"conduit/internal/channels"
	"conduit/internal/logging"
	"conduit/internal/protocol"
	"conduit/internal/tools"
	"conduit/internal/tui"
)

// wsTurnSink renders a TurnRunner turn as the WebSocket streaming protocol
// (StreamStart / StreamDelta / ToolEvent / StreamEnd).
type wsTurnSink struct {
	g          *Gateway
	client     *Client
	sessionKey string
	requestID  string
	// userText and media are the user message as stored (for mirrors'
	// stream_start); lt is the running turn's live delivery, set by Begin
	// (ws_threads_live.go).
	userText string
	media    []string
	lt       *wsLiveTurn

	// Reply text held for coalescing (delta, flushLocked). mu also orders
	// the turn's frames: the timer's flush and the next frame cannot
	// interleave.
	mu        sync.Mutex
	pending   strings.Builder
	lastFlush time.Time
	timer     *time.Timer
	// What the streamed reply is measured by (ws_chat_sink_perf.go): set
	// by Begin, read once by Finish.
	began      time.Time
	deltas     atomic.Int64
	firstDelta atomic.Int64 // nanoseconds after began; 0 = none yet
	observed   bool
}

// send delivers one of the turn's frames. The turn belongs to the session,
// not to the connection that started it: when that connection has gone
// (the app was restarted, the network changed) the frame goes to whichever
// connections have the session open now and may see it, so a client that
// reconnects mid-turn picks the stream back up.
// deltaCoalesce is how long reply text is held so that deltas arriving in
// a burst leave as one frame. The first delta after a pause goes out at
// once, so time to first token and a slowly streamed reply are unchanged;
// a fast stream becomes at most one frame per interval instead of one
// frame (JSON encoding, WebSocket write, about 230 bytes of envelope) per
// model token. 0 sends every delta as its own frame.
var deltaCoalesce = 25 * time.Millisecond

// send delivers a frame of the turn, after any reply text still held: a
// frame never overtakes text that came before it.
func (s *wsTurnSink) send(msg interface{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flushLocked()
	s.sendNow(msg)
}

// delta takes reply text from the model. Called from the provider's
// stream; the held remainder is sent by the timer, by the next frame of
// the turn or at the end of the model's message (done).
func (s *wsTurnSink) delta(text string, done bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending.WriteString(text)
	wait := deltaCoalesce - time.Since(s.lastFlush)
	if done || wait <= 0 {
		s.flushLocked()
		return
	}
	if s.timer == nil && s.pending.Len() > 0 {
		s.timer = time.AfterFunc(wait, func() {
			s.mu.Lock()
			s.timer = nil
			s.flushLocked()
			s.mu.Unlock()
		})
	}
}

// flushLocked sends the held reply text as one stream_delta. Callers hold
// s.mu.
func (s *wsTurnSink) flushLocked() {
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	if s.pending.Len() == 0 {
		return
	}
	text := s.pending.String()
	s.pending.Reset()
	now := time.Now()
	s.lastFlush = now
	s.sendNow(&protocol.StreamDelta{
		BaseMessage: protocol.BaseMessage{
			Type:      protocol.TypeStreamDelta,
			ID:        fmt.Sprintf("sd_%d", now.UnixNano()),
			Timestamp: now,
		},
		SessionKey: s.sessionKey,
		RequestID:  s.requestID,
		Delta:      text,
	})
}

func (s *wsTurnSink) sendNow(msg interface{}) {
	stampFrameTime(msg)
	if s.lt != nil {
		s.lt.deliver(msg) // numbered, mirrored and buffered
		return
	}
	if s.client != nil && !s.client.Gone() {
		s.g.sendToClient(s.client, msg)
		return
	}
	for _, c := range s.heirs() {
		s.g.sendToClient(c, msg)
	}
}

// heirs are the live connections that have the session open and belong to
// the owner or to the user who started the turn.
func (s *wsTurnSink) heirs() []*Client { return s.g.turnHeirs(s.client, s.sessionKey) }

// queuedNoticeText is the WS/TUI queued notice (conduit-31jg.66).
const queuedNoticeText = "Queued — I'll handle this right after the current request."

// Queued tells the client its message is waiting behind the session's
// running turn (conduit-31jg.66); its StreamStart arrives once that turn has
// finished. Sent as a command_response with command "queued", which older
// clients show as a plain system line.
func (s *wsTurnSink) Queued(ctx context.Context) {
	text := queuedNoticeText
	if steerOffered(ctx) {
		text = steerAckText // conduit-5uw3
	}
	s.notice(tui.QueuedNoticeCommand, text)
}

// notice sends a command_response tied to this sink's request to the
// connection that sent it (never mirrored: it answers that request).
func (s *wsTurnSink) notice(command, text string) {
	s.noticeID(command, text, "")
}

func (s *wsTurnSink) noticeID(command, text, messageID string) {
	msg := &protocol.CommandResponse{
		BaseMessage: protocol.BaseMessage{
			Type:      protocol.TypeCommandResponse,
			ID:        fmt.Sprintf("cr_%d", time.Now().UnixNano()),
			Timestamp: time.Now(),
		},
		SessionKey: s.sessionKey,
		RequestID:  s.requestID,
		Command:    command,
		Response:   text,
		MessageID:  messageID,
	}
	if s.client != nil && !s.client.Gone() {
		s.g.sendToClient(s.client, msg)
		return
	}
	for _, c := range s.heirs() {
		s.g.sendToClient(c, msg)
	}
}

func (s *wsTurnSink) Begin(ctx context.Context) ai.StreamCallback {
	now := time.Now()
	s.began = now
	userID := ai.CurrentUserMessageID(ctx)
	if s.client != nil && s.g != nil {
		s.lt = newLiveTurn(s.g, s.client, s.sessionKey, s.requestID, turnIDFrom(ctx),
			liveMessage(userID, "user", s.userText, s.media, now))
		s.g.liveTurns().put(s.lt)
	}
	s.send(&protocol.StreamStart{
		BaseMessage: protocol.BaseMessage{
			Type:      protocol.TypeStreamStart,
			ID:        fmt.Sprintf("ss_%d", now.UnixNano()),
			Timestamp: now,
		},
		SessionKey:    s.sessionKey,
		RequestID:     s.requestID,
		UserMessageID: userID,
		TraceID:       logging.TraceIDFromContext(ctx),
	})
	// The model's "waiting on the user" marker is not text for the user.
	var marker protocol.AwaitingUserFilter
	return func(delta string, done bool) {
		delta = marker.Push(delta)
		if done {
			delta += marker.Flush()
		}
		if delta == "" && !done {
			return
		}
		if delta != "" {
			s.countDelta()
		}
		s.delta(delta, done)
	}
}

func (s *wsTurnSink) Progress(string) {}

func (s *wsTurnSink) ToolEvent(_ context.Context, event tools.ToolEventInfo) {
	s.send(&protocol.ToolEvent{
		BaseMessage: protocol.BaseMessage{
			Type:      protocol.TypeToolEvent,
			ID:        fmt.Sprintf("te_%d", time.Now().UnixNano()),
			Timestamp: time.Now(),
		},
		SessionKey: s.sessionKey,
		RequestID:  s.requestID,
		ToolName:   event.ToolName,
		EventType:  event.EventType,
		Args:       toolEventArgs(event.Args),
		Result:     event.Result,
		Error:      event.Error,
		Duration:   event.Duration,
	})
}

func (s *wsTurnSink) streamEnd(content string, res *TurnResult) {
	end := &protocol.StreamEnd{
		BaseMessage: protocol.BaseMessage{
			Type:      protocol.TypeStreamEnd,
			ID:        fmt.Sprintf("se_%d", time.Now().UnixNano()),
			Timestamp: time.Now(),
		},
		SessionKey: s.sessionKey,
		RequestID:  s.requestID,
		Content:    content,
	}
	if res != nil {
		end.MessageID = res.ReplyMessageID
	}
	// Only when the model was asked to mark its replies: a rich client is
	// showing the session (rich_client_display.go). Otherwise the field is
	// left out and the client is on its own.
	if res != nil && content != "" && s.g.displaysFor(s.sessionKey).count > 0 {
		awaiting := res.AwaitingUser
		end.AwaitingUser = &awaiting
	}
	if res != nil && res.Usage != nil {
		end.PromptTokens = res.Usage.PromptTokens
		end.CompletionTokens = res.Usage.CompletionTokens
		end.TotalTokens = res.Usage.TotalTokens
		end.ContextTokens = res.Usage.Context()
		end.Model = res.Model
		if s.g.ai != nil {
			// The model's window, so a client can show how full the
			// context is without asking (the TUI path already sends it).
			provider := res.SessionProvider
			if !res.sessionRead && s.g.sessions != nil {
				if session, err := s.g.sessions.GetSession(s.sessionKey); err == nil && session != nil {
					provider = session.Context["provider"]
				}
			}
			if provider == "" && res.Model != "" {
				provider = s.g.ai.ResolveProviderForModel(res.Model)
			}
			if provider == "" {
				provider = s.g.ai.DefaultProviderName()
			}
			model := res.Model
			if model == "" {
				model = s.g.ai.DefaultModel()
				end.Model = model
			}
			end.ContextWindow = s.g.contextWindowFor(provider, model)
		}
		end.RequestCost = res.RequestCost
		end.SessionCost = res.SessionCost
	}
	s.send(end)
}

func (s *wsTurnSink) Finish(ctx context.Context, res *TurnResult) {
	s.observeTurn(ctx, res)
	if s.lt != nil {
		defer s.lt.end() // after the last frame below
	}
	// Other connections that have the session open learn that the turn is
	// over. One of them may be the same app after a reconnect: the stream
	// went to the connection that started the turn, which is gone, so this
	// is its cue to read the stored reply.
	if !res.Dropped && !res.Steered {
		defer s.g.notifySessionWatchers(s.sessionKey, s.client, true)
	}
	switch {
	case res.Dropped:
		// Stopped while queued; nothing was started. Only a live
		// connection is told (threads.live.v1): older clients never were.
		if s.client != nil && !s.client.Gone() && s.client.LiveCapable() {
			s.notice(protocol.CommandDropped, "Dropped: the conversation was stopped before this message ran.")
		}
		return
	case res.Steered:
		// conduit-5uw3: folded into the running turn. Close this request
		// with a "steered" notice; a StreamEnd would end that turn's stream.
		s.noticeID(tui.SteeredNoticeCommand, steeredNoticeText, res.UserMessageID)
		return
	case res.Cancelled:
		log.Printf("WS request cancelled for session: %s", s.sessionKey)
		if s.lt != nil {
			s.lt.cancelled()
		}
		return
	case res.Err != nil:
		log.Printf("Error generating AI response for WS client: %v", res.Err)
		s.sendError("ai_error", ai.UserFriendlyError(res.Err))
		// Send StreamEnd with empty content to signal completion
		s.streamEnd("", nil)
		s.sessionInfo()
		return
	}
	if !res.Delivered() {
		// Silent/empty: StreamEnd with empty content so the client stops its
		// streaming state.
		log.Printf("Silent response detected in WS chat (%d chars), suppressing", len(res.Raw))
		s.streamEnd("", res)
		s.sessionInfo()
		return
	}
	// Sanitize internal markers — TUI doesn't support reply threading
	s.streamEnd(channels.SanitizeOutgoingText(res.Content), res)
	s.sessionInfo()
	if s.client != nil {
		s.g.pushTurnFinished(s.client.TurnPrincipal(), s.sessionKey, res.AwaitingUser, s.began, s.client.Gone())
	}
}

// sendError sends the turn's error: to the starting connection exactly as
// before, and numbered to the turn's live connections.
func (s *wsTurnSink) sendError(code, message string) {
	if s.lt == nil {
		s.g.sendErrorToClient(s.client, s.sessionKey, code, message)
		return
	}
	s.lt.deliverError(&protocol.ErrorResponse{
		BaseMessage: protocol.BaseMessage{
			Type:      protocol.TypeErrorResponse,
			ID:        fmt.Sprintf("err_%d", time.Now().UnixNano()),
			Timestamp: time.Now(),
		},
		SessionKey: s.sessionKey,
		Code:       code,
		Message:    message,
	})
}

// sessionInfo tells a client that shows the session's state (model,
// context meter; session.info.v1) where it stands after the turn. The
// numbers come from the session store, which the router has updated by
// now, so the meter agrees with /context even when the turn reported no
// usage of its own.
func (s *wsTurnSink) sessionInfo() {
	s.g.sendSessionInfoState(s.client, s.sessionKey, true)
}

// toolEventArgs renders a tool call's arguments for a client's activity
// view: JSON, so a client can pretty-print or parse them. Go's %v form is
// the fallback for the rare value JSON cannot encode.
func toolEventArgs(args map[string]interface{}) string {
	if len(args) == 0 {
		return ""
	}
	if raw, err := json.Marshal(args); err == nil {
		return string(raw)
	}
	return fmt.Sprintf("%v", args)
}

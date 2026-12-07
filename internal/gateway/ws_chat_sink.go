package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"conduit/internal/ai"
	"conduit/internal/channels"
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
}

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

// notice sends a command_response tied to this sink's request.
func (s *wsTurnSink) notice(command, text string) {
	s.g.sendToClient(s.client, &protocol.CommandResponse{
		BaseMessage: protocol.BaseMessage{
			Type:      protocol.TypeCommandResponse,
			ID:        fmt.Sprintf("cr_%d", time.Now().UnixNano()),
			Timestamp: time.Now(),
		},
		SessionKey: s.sessionKey,
		RequestID:  s.requestID,
		Command:    command,
		Response:   text,
	})
}

func (s *wsTurnSink) Begin(context.Context) ai.StreamCallback {
	s.g.sendToClient(s.client, &protocol.StreamStart{
		BaseMessage: protocol.BaseMessage{
			Type:      protocol.TypeStreamStart,
			ID:        fmt.Sprintf("ss_%d", time.Now().UnixNano()),
			Timestamp: time.Now(),
		},
		SessionKey: s.sessionKey,
		RequestID:  s.requestID,
	})
	return func(delta string, done bool) {
		if delta == "" {
			return
		}
		s.g.sendToClient(s.client, &protocol.StreamDelta{
			BaseMessage: protocol.BaseMessage{
				Type:      protocol.TypeStreamDelta,
				ID:        fmt.Sprintf("sd_%d", time.Now().UnixNano()),
				Timestamp: time.Now(),
			},
			SessionKey: s.sessionKey,
			RequestID:  s.requestID,
			Delta:      delta,
		})
	}
}

func (s *wsTurnSink) Progress(string) {}

func (s *wsTurnSink) ToolEvent(_ context.Context, event tools.ToolEventInfo) {
	s.g.sendToClient(s.client, &protocol.ToolEvent{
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
	if res != nil && res.Usage != nil {
		end.PromptTokens = res.Usage.PromptTokens
		end.CompletionTokens = res.Usage.CompletionTokens
		end.TotalTokens = res.Usage.TotalTokens
		end.ContextTokens = res.Usage.Context()
		end.Model = res.Model
		if s.g.ai != nil {
			// The model's window, so a client can show how full the
			// context is without asking (the TUI path already sends it).
			provider := ""
			if s.g.sessions != nil {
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
	s.g.sendToClient(s.client, end)
}

func (s *wsTurnSink) Finish(_ context.Context, res *TurnResult) {
	// Other connections that have the session open learn that the turn is
	// over. One of them may be the same app after a reconnect: the stream
	// went to the connection that started the turn, which is gone, so this
	// is its cue to read the stored reply.
	if !res.Dropped && !res.Steered {
		defer s.g.notifySessionWatchers(s.sessionKey, s.client, true)
	}
	switch {
	case res.Dropped:
		return // stopped while queued; nothing was started
	case res.Steered:
		// conduit-5uw3: folded into the running turn. Close this request
		// with a "steered" notice; a StreamEnd would end that turn's stream.
		s.notice(tui.SteeredNoticeCommand, steeredNoticeText)
		return
	case res.Cancelled:
		log.Printf("WS request cancelled for session: %s", s.sessionKey)
		return
	case res.Err != nil:
		log.Printf("Error generating AI response for WS client: %v", res.Err)
		s.g.sendErrorToClient(s.client, s.sessionKey, "ai_error", ai.UserFriendlyError(res.Err))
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

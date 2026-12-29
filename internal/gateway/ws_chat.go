package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"conduit/internal/ai"
	"conduit/internal/approval"
	"conduit/internal/monitoring"
	"conduit/internal/protocol"
	"conduit/internal/sessions"
	"conduit/internal/threads"
)

// sendToClient sends a protocol message to a WebSocket client (non-blocking)
func (g *Gateway) sendToClient(client *Client, msg interface{}) {
	data, err := json.Marshal(msg)
	if err != nil {
		log.Printf("Failed to marshal message for client %s: %v", client.ID, err)
		return
	}
	_, delta := msg.(*protocol.StreamDelta)
	g.sendEncoded(client, frameTypeIndex(msg), data, delta)
}

// sendEncoded queues an encoded frame of type ft (frameTypeIndex) for a
// client (non-blocking). The same bytes may be queued for several
// clients: nothing writes to them.
func (g *Gateway) sendEncoded(client *Client, ft int, data []byte, delta bool) {
	if !queueFrame(client, ft, data) {
		// The client is not keeping up. A streaming delta can be lost
		// without harm: stream_end carries the whole reply. Any other
		// frame leaves a hole the client cannot see (a missing stream_end
		// shows a turn as running for ever), so the connection is closed
		// instead: the client reconnects and reads the session's state
		// afresh.
		if delta {
			monitoring.Perf().WSDroppedDeltas.Inc()
			return
		}
		g.dropSlowClient(client)
	}
}

// dropSlowClient closes the connection of a client whose send buffer is
// full. Once per client; later frames for it are discarded quietly.
func (g *Gateway) dropSlowClient(client *Client) {
	client.overflowOnce.Do(func() {
		monitoring.Perf().WSSlowClientCloses.Inc()
		g.logger.Warn("websocket client is not reading; closing the connection",
			"client_id", client.ID, "buffered", len(client.Send))
		closeClient(client, websocket.CloseTryAgainLater, "send buffer full")
	})
}

// sendErrorToClient sends an error response to a WebSocket client
func (g *Gateway) sendErrorToClient(client *Client, sessionKey, code, message string) {
	g.sendToClient(client, &protocol.ErrorResponse{
		BaseMessage: protocol.BaseMessage{
			Type:      protocol.TypeErrorResponse,
			ID:        fmt.Sprintf("err_%d", time.Now().UnixNano()),
			Timestamp: time.Now(),
		},
		SessionKey: sessionKey,
		Code:       code,
		Message:    message,
	})
}

// handleWebSocketChat processes a chat message from a WebSocket client
func (g *Gateway) handleWebSocketChat(ctx context.Context, client *Client, msg *protocol.ChatMessage) {
	log.Printf("WebSocket chat from %s: %d chars (session: %s)", client.ID, len(msg.Text), msg.SessionKey)

	// Track activity
	if g.monitoring != nil && g.monitoring.MetricsCollector != nil {
		g.monitoring.MetricsCollector.MarkActivity()
	}

	// Determine user ID: prefer message field, fall back to client field.
	// Only owner tokens may name another user (conduit-31jg.67).
	userID, ok := wsUserID(client, msg.UserID)
	if !ok {
		g.sendErrorToClient(client, msg.SessionKey, "forbidden", "This token may only act as its own user")
		return
	}

	// Determine session key
	channelID := wsChatChannel(userID)
	// A threads.v1 connection writing in its principal's Main acts on
	// Main's chat, whichever token it holds, so /topic and /home move Main
	// on every device (ws_threads_main.go).
	if ch, uid, ok := g.threadMainChat(client, msg.SessionKey); ok {
		channelID, userID = ch, uid
	}
	explicit := msg.SessionKey != ""
	sessionKey := msg.SessionKey
	if sessionKey == "" {
		sessionKey = client.SessionKey()
	}

	// Retrieve existing session by key. An explicit key wins (TUI tabs); no
	// key, an unknown key or the chat's home session follows the chat's
	// topic pointer like channel ingress (conduit-tui-topics-c90u).
	var session *sessions.Session
	var notice string
	var err error
	if sessionKey != "" {
		session, err = g.sessions.GetSession(sessionKey)
	}
	if g.wsFollowsTopicPointer(session, explicit, channelID, userID) {
		session, notice, err = g.resolveWSChatSession(client, channelID, userID)
	}
	if err != nil {
		log.Printf("Error getting session for WS client %s: %v", client.ID, err)
		g.sendErrorToClient(client, sessionKey, "session_error", "Failed to get or create session")
		return
	}
	if !wsCanAccessSession(client, session) {
		g.logger.Warn("websocket session access denied", "client", client.Role, "session_key", session.Key)
		g.sendErrorToClient(client, sessionKey, "forbidden", "This token cannot access that session")
		return
	}
	// An archived thread is read-only for clients that keep threads
	// (unarchive it to write in it). For any other client the turn gate
	// reopens the thread first (threadTurnGate), so nothing is written to
	// an archived thread unseen.
	if client.ThreadsCapable() && g.threadArchivedSession(session.Key) {
		g.sendArchivedChatError(client, session.Key, msg.RequestID)
		return
	}
	// threads.live.v1: chat_message.mode (ws_threads_live_chat.go).
	live := client.LiveCapable()
	if live && msg.Mode != protocol.ChatModeNormal && msg.Mode != protocol.ChatModeInterrupt {
		g.sendChatRefusal(client, session.Key, msg.RequestID, "invalid_request", "mode must be empty or \"interrupt\"")
		return
	}
	// An interrupt carries the message that replaces the turn; to stop
	// without one, clients send /stop.
	interrupt := live && msg.Mode == protocol.ChatModeInterrupt
	if interrupt && strings.TrimSpace(msg.Text) == "" && len(msg.Attachments) == 0 {
		g.sendChatRefusal(client, session.Key, msg.RequestID, "invalid_request", "an interrupt needs a message; send /stop to stop")
		return
	}
	if notice != "" {
		g.sendWSNotice(client, session.Key, notice)
	}

	// Update client's active session
	client.SetSessionKey(session.Key) // conduit-31jg.25

	// conduit-31jg.43: consume approval replies before the transcript and the
	// per-session turn lock (see approval_wiring.go). Only owner tokens may
	// approve (conduit-31jg.55), and members their own prompts: a reply
	// answers only a ticket of the same principal (multi-user phase 1).
	if client.Owner || client.TurnPrincipal().IsMember() {
		in := approval.Inbound{
			ChannelID: session.ChannelID, UserID: userID, SessionKey: session.Key,
			Text: msg.Text, Notify: g.wsApprovalNotifier(client, session.Key),
			Principal: client.TurnPrincipal(),
		}
		// A live connection may answer a prompt another device of the
		// principal was shown (ws_threads_live_approval.go). An
		// interrupt that is an approval reply is that reply: it stops
		// nothing.
		if g.approvals.HandleReply(ctx, g.approvalReplyInbound(client, session, in)) {
			return
		}
	}

	// Check for commands (an interrupt that is a command is that command
	// and stops nothing, except /stop itself)
	text := strings.TrimSpace(msg.Text)
	if strings.HasPrefix(text, "/") {
		g.handleWebSocketCommandFromChat(ctx, client, channelID, userID, session.Key, text)
		return
	}

	if g.ai == nil {
		g.sendErrorToClient(client, session.Key, "ai_error", "AI is not available")
		return
	}
	if text == "" && len(msg.Attachments) == 0 {
		return // nothing to answer
	}

	requestID := msg.RequestID
	if requestID == "" {
		requestID = fmt.Sprintf("req_%d", time.Now().UnixNano())
	}

	// conduit-31jg.35: the shared TurnRunner owns the turn lock, transcript
	// persistence (inside the lock, conduit-31jg.22), /stop registration
	// (conduit-31jg.23), SPAR reflection, cost and compaction.
	// Images sent with the message (rich clients). Same treatment as a
	// Telegram photo: the model sees the picture when its provider takes
	// images, a transcription otherwise; the transcript stores a marker.
	turnText, storeText := msg.Text, ""
	var attachments []ai.Attachment
	var ingestUsage ai.Usage
	var storeMetadata map[string]string
	if len(msg.Attachments) > 0 {
		if !client.Owner && !g.photosFor(client.TurnPrincipal()) {
			g.sendErrorToClient(client, session.Key, "forbidden", "This account cannot send pictures")
			return
		}
		var attErr error
		attachments, turnText, storeText, attErr = g.chatAttachments(client.TurnPrincipal(), msg.Attachments, msg.Text)
		if attErr != nil {
			g.sendErrorToClient(client, session.Key, "invalid_request", attErr.Error())
			return
		}
	}
	if interrupt {
		// The message is acceptable: stop whatever runs or waits in the
		// session (as /stop), then this message runs as the next turn.
		g.liveStop(client, session.Key)
	}
	if len(attachments) > 0 {
		turnText, attachments, ingestUsage = g.preparePhotoAttachments(ctx, session, turnText, attachments)
		// The ids go with the stored message, so thread history can show
		// the pictures (threads.MetadataMediaIDs).
		storeMetadata = map[string]string{threads.MetadataMediaIDs: strings.Join(msg.Attachments, ",")}
	}

	origin, nonInteractive := g.wsTurnOrigin(client, session, userID) // conduit-31jg.43/.55
	// conduit-5uw3: replies go to this connection, so only its own messages
	// steer its turn; a live connection's replies reach every live device
	// of the principal, so its scope is the principal's session.
	steerScope := "ws:" + client.ID
	if live {
		steerScope = liveSteerScope(client.TurnPrincipal(), session.Key)
	}
	stored := storeText
	if stored == "" {
		stored = msg.Text
	}
	g.turns().Run(ctx, TurnRequest{
		Session:              session,
		ChannelID:            session.ChannelID,
		UserID:               userID,
		Text:                 turnText,
		StoreText:            storeText,
		StoreMetadata:        storeMetadata,
		Attachments:          attachments,
		IngestSideCalls:      ingestUsage,
		Origin:               origin,
		NonInteractiveSource: nonInteractive,
		SanitizeStored:       true,
		SteerScope:           steerScope,
		Principal:            client.TurnPrincipal(),
		ClientID:             client.ID,
		ClientName:           client.ClientName(),
		RequestID:            requestID,
	}, &wsTurnSink{g: g, client: client, sessionKey: session.Key, requestID: requestID,
		userText: stored, media: msg.Attachments})
}

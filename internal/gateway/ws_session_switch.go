package gateway

import (
	"fmt"
	"strings"
	"time"

	"conduit/internal/protocol"
	"conduit/internal/sessions"
)

// handleWebSocketSessionSwitch handles session management requests
func (g *Gateway) handleWebSocketSessionSwitch(client *Client, msg *protocol.SessionSwitch) {
	// Only owner tokens may create, switch to or list another user's
	// sessions (conduit-31jg.67).
	userID, ok := wsUserID(client, msg.UserID)
	if !ok {
		g.sendErrorToClient(client, "", "forbidden", "This token may only act as its own user")
		return
	}

	switch msg.Action {
	case "create":
		// Create a new session
		channelID := fmt.Sprintf("tui_%s_%d", userID, time.Now().UnixNano())
		session, err := g.sessions.GetOrCreateSession(userID, channelID)
		if err != nil {
			g.sendErrorToClient(client, "", "session_error", fmt.Sprintf("Failed to create session: %v", err))
			return
		}
		client.SetSessionKey(session.Key) // conduit-31jg.25

		g.sendToClient(client, &protocol.SessionSwitch{
			BaseMessage: protocol.BaseMessage{
				Type:      protocol.TypeSessionSwitch,
				ID:        fmt.Sprintf("ss_%d", time.Now().UnixNano()),
				Timestamp: time.Now(),
			},
			SessionKey: session.Key,
			Action:     "created",
			RequestID:  msg.RequestID, // Pass through the request ID for correlation
			CreatedAt:  session.CreatedAt,
		})

	case "switch":
		if msg.SessionKey == "" {
			g.sendErrorToClient(client, "", "invalid_request", "Session key required for switch")
			return
		}

		// Verify session exists
		session, err := g.sessions.GetSession(msg.SessionKey)
		if err != nil {
			g.sendErrorToClient(client, "", "session_error", fmt.Sprintf("Session not found: %v", err))
			return
		}
		if !wsCanAccessSession(client, session) {
			g.logger.Warn("websocket session switch denied", "client", client.Role, "session_key", msg.SessionKey)
			g.sendErrorToClient(client, "", "forbidden", "This token cannot access that session")
			return
		}

		client.SetSessionKey(session.Key) // conduit-31jg.25

		// Get message history for the session (none when a threads.v1
		// client asked for none: it pages history with thread_history).
		var messages []sessions.Message
		if !(client.ThreadsCapable() && msg.HistoryOff()) {
			messages, _ = g.sessions.GetMessages(session.Key, 100)
		}
		var history []protocol.MessageInfo
		for _, m := range messages {
			history = append(history, protocol.MessageInfo{
				Role:      m.Role,
				Content:   m.Content,
				Timestamp: m.Timestamp,
			})
		}

		g.sendToClient(client, &protocol.SessionSwitch{
			BaseMessage: protocol.BaseMessage{
				Type:      protocol.TypeSessionSwitch,
				ID:        fmt.Sprintf("ss_%d", time.Now().UnixNano()),
				Timestamp: time.Now(),
			},
			SessionKey: session.Key,
			Action:     "switched",
			Model:      g.sessionAsRun(session).Context["model"],
			CreatedAt:  session.CreatedAt,
			History:    history,
		})
		// A client that shows session state learns where the session
		// stands, including whether a turn is still running in it: that
		// is how a client that reconnects picks its work back up.
		g.sendSessionInfo(client, session.Key)
		// A live connection opening a session mid-turn is caught up.
		g.liveJoin(client, session.Key)

	case "history", "watch":
		// Read a session's recent messages without moving to it. A rich
		// client uses it to show a sub-agent's transcript: the sub-agent
		// has its own session, and the client's active session must stay
		// where it is.
		//
		// "watch" also opens the session on this connection (its canvas
		// ops and session info are delivered here from then on) and
		// reports where it stands. A client with several conversations
		// sends it for each after reconnecting: unlike "switch" it leaves
		// the connection's active session alone, so the order the answers
		// are handled in does not matter.
		if msg.SessionKey == "" {
			g.sendErrorToClient(client, "", "invalid_request", "Session key required for history")
			return
		}
		session, err := g.sessions.GetSession(msg.SessionKey)
		if err != nil {
			g.sendErrorToClient(client, "", "session_error", "Session not found")
			return
		}
		if !wsCanAccessSession(client, session) {
			g.logger.Warn("websocket session history denied", "client", client.Role, "session_key", msg.SessionKey)
			g.sendErrorToClient(client, "", "forbidden", "This token cannot access that session")
			return
		}
		answer := "history"
		if msg.Action == "watch" {
			client.Watch(session.Key)
			answer = "watched"
		}
		var messages []sessions.Message
		if !(msg.Action == "watch" && client.ThreadsCapable() && msg.HistoryOff()) {
			messages, _ = g.sessions.GetMessages(session.Key, 200)
		}
		history := make([]protocol.MessageInfo, 0, len(messages))
		for _, m := range messages {
			history = append(history, protocol.MessageInfo{Role: m.Role, Content: m.Content, Timestamp: m.Timestamp})
		}
		g.sendToClient(client, &protocol.SessionSwitch{
			BaseMessage: protocol.BaseMessage{
				Type:      protocol.TypeSessionSwitch,
				ID:        fmt.Sprintf("ss_%d", time.Now().UnixNano()),
				Timestamp: time.Now(),
			},
			SessionKey: session.Key,
			Action:     answer,
			RequestID:  msg.RequestID,
			History:    history,
		})
		if msg.Action == "watch" {
			g.sendSessionInfo(client, session.Key)
			g.liveJoin(client, session.Key)
		}

	case "policy":
		// Stop the session's work when no client has had it open for a
		// while. Off unless a client asks: by default a turn outlives the
		// connection that started it.
		if msg.SessionKey == "" {
			g.sendErrorToClient(client, "", "invalid_request", "Session key required for policy")
			return
		}
		session, err := g.sessions.GetSession(msg.SessionKey)
		if err != nil {
			g.sendErrorToClient(client, "", "session_error", "Session not found")
			return
		}
		if !wsCanAccessSession(client, session) {
			g.sendErrorToClient(client, "", "forbidden", "This token cannot access that session")
			return
		}
		// Only a conversation that lives on WebSocket clients can be tied
		// to them: a Telegram chat, a cron job or a sub-agent must not be
		// stopped because an app went away.
		if !strings.HasPrefix(session.ChannelID, "tui_") {
			g.sendErrorToClient(client, "", "invalid_request",
				"Stop-on-disconnect applies only to sessions started from a WebSocket or TUI client")
			return
		}
		if msg.StopOnDisconnect != nil {
			g.ws.disconnect.set(session.Key, *msg.StopOnDisconnect, msg.GraceSeconds)
			// A synced thread keeps its policy on its row (no frame
			// changes for this connection).
			g.persistThreadPolicy(session.Key, *msg.StopOnDisconnect, msg.GraceSeconds)
		}
		g.sendSessionInfo(client, session.Key)

	case "list":
		// Get all sessions for this user
		sessions, err := g.sessions.GetSessionsByUser(userID, 50)
		if err != nil {
			g.sendErrorToClient(client, "", "session_error", fmt.Sprintf("Failed to list sessions: %v", err))
			return
		}

		var sessionInfos []protocol.SessionInfo
		for _, s := range sessions {
			// Only the member lists a member's sessions (a Telegram
			// member's sessions carry the chat's user ID).
			if !wsCanAccessSession(client, &s) {
				continue
			}
			// Determine origin tag from channel ID
			origin := "TUI"
			if strings.HasPrefix(s.ChannelID, "telegram") {
				origin = "TG"
			} else if strings.HasPrefix(s.ChannelID, "ssh") {
				origin = "SSH"
			}

			sessionInfos = append(sessionInfos, protocol.SessionInfo{
				Key:          s.Key,
				UserID:       s.UserID,
				ChannelID:    s.ChannelID,
				CreatedAt:    s.CreatedAt,
				LastMessage:  s.UpdatedAt,
				MessageCount: s.MessageCount,
				Metadata:     map[string]string{"origin": origin},
			})
		}

		g.sendToClient(client, &protocol.SessionSwitch{
			BaseMessage: protocol.BaseMessage{
				Type:      protocol.TypeSessionSwitch,
				ID:        fmt.Sprintf("ss_%d", time.Now().UnixNano()),
				Timestamp: time.Now(),
			},
			Action:   "list",
			Sessions: sessionInfos,
		})

	default:
		g.sendErrorToClient(client, "", "invalid_request", fmt.Sprintf("Unknown session action: %s", msg.Action))
	}
}

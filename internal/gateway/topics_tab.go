package gateway

import (
	"context"
	"fmt"
	"strings"
	"time"

	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/sessions"
	"conduit/internal/topics"
)

// The terminal's tabs each name their own session, and a session a client
// names wins over the chat's topic pointer. So that "/topic trip" is true of
// the tab it is typed in, that tab is moved to the topic's session, and home
// again on /home, on closing the topic or on parking it. Clients with threads
// or a canvas place their conversations themselves.

// topicTabMove runs a topic command (run) typed in the tab that shows
// sessionKey and returns the key of the session the tab is to show now, ""
// when it stays. resolve finds the session the chat's pointer leads to.
func (g *Gateway) topicTabMove(channelID, userID, sessionKey, text string, resolve func() (*sessions.Session, string, error), run func()) string {
	where := func() (key, slug string) {
		if store := g.topicStore(); store != nil {
			if tp, err := store.Active(topicChatKey(channelID, userID)); err == nil && tp != nil {
				slug = shownSlug(tp.Slug)
			}
		}
		if s, _, err := resolve(); err == nil {
			key = s.Key
		}
		return key, slug
	}
	before, _ := where()
	run()
	after, slug := where()
	// Moved by the command itself, or this tab was where the chat was.
	if after == "" || after == sessionKey || (!topicCommandLedTo(text, slug) && (sessionKey != before || after == before)) {
		return ""
	}
	return after
}

// wsTopicTab is topicTabMove for a WebSocket client: it opens the session in
// the client's tab and returns the key of the session the client is in.
func (g *Gateway) wsTopicTab(client *Client, channelID, userID, sessionKey, text string, run func()) string {
	person := client.Owner || client.TurnPrincipal().IsMember()
	if !person || client.ThreadsCapable() || client.SurfaceCapable() {
		run()
		return sessionKey
	}
	key := g.topicTabMove(channelID, userID, sessionKey, text, func() (*sessions.Session, string, error) {
		return g.resolveWSChatSession(client, channelID, userID)
	}, run)
	if key == "" || !g.openInTab(client, key) {
		return sessionKey
	}
	return key
}

// directTopicCommand is /topic and /home in the owner's in-process terminal.
// It returns the answer and the session its tab is to show now ("" = the
// same).
func (g *Gateway) directTopicCommand(ctx context.Context, userID, sessionKey, text string) (reply, open string) {
	channelID := wsChatChannel(userID)
	ctx = withTopicOwnerAccess(principal.With(ctx, principal.Owner))
	open = g.topicTabMove(channelID, userID, sessionKey, text, func() (*sessions.Session, string, error) {
		return g.resolveSessionForChat(channelID, userID)
	}, func() { reply, _ = g.topicCommand(ctx, channelID, userID, text) })
	return reply, open
}

// topicCommandLedTo reports whether text asks for the place the chat is now
// at: the topic slug, or home when slug is "".
func topicCommandLedTo(text, slug string) bool {
	fields := strings.Fields(text)
	if len(fields) > 0 && fields[0] == "/home" {
		return slug == ""
	}
	if len(fields) != 2 {
		return false
	}
	if strings.EqualFold(fields[1], "home") {
		return slug == ""
	}
	want, err := topics.NormalizeSlug(fields[1])
	return err == nil && want == slug
}

// openInTab opens a session in the client's current tab, with its history,
// and reports whether it did.
func (g *Gateway) openInTab(client *Client, key string) bool {
	s, err := g.sessions.GetSession(key)
	if err != nil || !wsCanAccessSession(client, s) {
		return false
	}
	client.SetSessionKey(key)
	messages, err := g.sessions.GetMessages(key, 100)
	if err != nil {
		g.logger.Warn("topics: history not read", "error", err)
	}
	history := make([]protocol.MessageInfo, 0, len(messages))
	for _, m := range messages {
		history = append(history, protocol.MessageInfo{Role: m.Role, Content: m.Content, Timestamp: m.Timestamp})
	}
	g.sendToClient(client, &protocol.SessionSwitch{
		BaseMessage: protocol.BaseMessage{Type: protocol.TypeSessionSwitch, ID: fmt.Sprintf("ss_%d", time.Now().UnixNano()), Timestamp: time.Now()},
		SessionKey:  key,
		Action:      "switched",
		Model:       g.sessionAsRun(s).Context["model"],
		CreatedAt:   s.CreatedAt,
		History:     history,
	})
	return true
}

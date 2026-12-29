package gateway

import (
	"fmt"
	"strings"
	"time"

	"conduit/internal/protocol"
	"conduit/internal/topics"
)

// The terminal's tabs each name their own session, and a session a client
// names wins over the chat's topic pointer. So that "/topic trip" is true of
// the tab a member types it in, that tab is moved to the topic's session,
// and home again on /home, on closing the topic or on parking it. Clients
// with threads or a canvas place their conversations themselves.

// memberTopicTab runs a topic command (run) of a member's client and moves
// the client's open conversation where the command says. It returns the key
// of the session the client is in afterwards.
func (g *Gateway) memberTopicTab(client *Client, channelID, userID, sessionKey, text string, run func()) string {
	if !client.TurnPrincipal().IsMember() || client.ThreadsCapable() || client.SurfaceCapable() {
		run()
		return sessionKey
	}
	where := func() (key, slug string) {
		if store := g.topicStore(); store != nil {
			if tp, err := store.Active(topicChatKey(channelID, userID)); err == nil && tp != nil {
				slug = shownSlug(tp.Slug)
			}
		}
		if s, _, err := g.resolveWSChatSession(client, channelID, userID); err == nil {
			key = s.Key
		}
		return key, slug
	}
	before, _ := where()
	run()
	after, slug := where()
	// Moved by the command itself, or this tab was where the chat was.
	if after == "" || after == sessionKey || (!topicCommandLedTo(text, slug) && (sessionKey != before || after == before)) {
		return sessionKey
	}
	g.openInTab(client, after)
	return after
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

// openInTab opens a session in the client's current tab, with its history.
func (g *Gateway) openInTab(client *Client, key string) {
	s, err := g.sessions.GetSession(key)
	if err != nil || !wsCanAccessSession(client, s) {
		return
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
}

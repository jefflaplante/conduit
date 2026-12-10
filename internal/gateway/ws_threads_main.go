package gateway

import (
	"context"
	"errors"

	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/sessions"
	"conduit/internal/threads"
)

// Main: one shared thread per principal (owner decision 2). Its row points
// at the session a keyless chat of the principal's chat resolves to (the
// home session, or the topic /topic switched to) and its home_session_key
// at the chat's home session. The chat is that of the connection that
// first synced; every other device addresses Main by its session key, and
// a threads.v1 connection's chat or command in Main acts on Main's chat
// (threadMainChat), so /topic and /home from any device move Main for all.

// mainChatFor returns the chat (channel, user) a connection's Main uses
// when the principal has no Main yet.
func mainChatFor(client *Client) (channelID, userID string) {
	uid := wsIdentity(client)
	return wsChatChannel(uid), uid
}

// resolveMainSessions resolves the chat's current session and its home.
func (g *Gateway) resolveMainSessions(p principal.Principal, channelID, userID string) (current, home string, err error) {
	s, _, err := g.resolveChatSessionFor(p, channelID, userID)
	if err != nil {
		return "", "", err
	}
	if !isTopicSessionKey(s.Key) {
		return s.Key, s.Key, nil
	}
	h, err := g.sessions.GetOrCreateSession(userID, channelID)
	if err != nil {
		return "", "", err
	}
	return s.Key, h.Key, nil
}

// ensureMainLocked makes sure the connection's principal has a Main on a
// live session, re-resolving it when it has one. svc.mu is held. A change
// is delivered.
func (g *Gateway) ensureMainLocked(ctx context.Context, client *Client) error {
	svc := g.threadsSvc
	p := client.TurnPrincipal()
	cur, err := svc.store.Get(ctx, p.ID, threads.MainID)
	var channelID, userID string
	switch {
	case errors.Is(err, threads.ErrNotFound):
		channelID, userID = mainChatFor(client)
	case err != nil:
		return err
	default:
		var ok bool
		if channelID, userID, ok = g.mainChat(cur); !ok {
			channelID, userID = mainChatFor(client)
		}
	}
	// The connection gets the snapshot that follows instead of a put.
	return g.moveMainLocked(ctx, p, channelID, userID, client)
}

// mainChat returns the chat Main follows, from its home session (or its
// current one when the home is gone).
func (g *Gateway) mainChat(t threads.Thread) (channelID, userID string, ok bool) {
	for _, key := range []string{t.HomeSessionKey, t.SessionKey} {
		if key == "" {
			continue
		}
		if s, err := g.sessions.GetSession(key); err == nil {
			return s.ChannelID, s.UserID, true
		}
	}
	return "", "", false
}

// moveMainLocked points p's Main at what the chat resolves to now and
// delivers the put when it moved (to every connection but except, which
// may be nil). svc.mu is held.
func (g *Gateway) moveMainLocked(ctx context.Context, p principal.Principal, channelID, userID string, except *Client) error {
	current, home, err := g.resolveMainSessions(p, channelID, userID)
	if err != nil {
		return err
	}
	t, rev, changed, err := g.threadsSvc.store.EnsureMain(ctx, p.ID, current, home)
	if err != nil {
		return err
	}
	if changed {
		info := g.threadInfo(t, 0)
		g.deliverThreadOpExceptLocked(p.ID, &protocol.ThreadOp{Op: protocol.ThreadOpPut, Rev: rev, Thread: &info}, except)
	}
	return nil
}

// refreshMain re-resolves one Main row (its session is gone, or its chat's
// topic pointer moved).
func (g *Gateway) refreshMain(ctx context.Context, t threads.Thread) {
	p, err := principal.Parse(t.Principal)
	if err != nil {
		return
	}
	channelID, userID, ok := g.mainChat(t)
	if !ok {
		return // resolved again from the next connection's snapshot
	}
	svc := g.threadsSvc
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if err := g.moveMainLocked(ctx, p, channelID, userID, nil); err != nil {
		g.logger.Warn("threads: Main not moved", "principal", t.Principal, "error", err)
	}
}

// threadsPointerMoved is called after a topic pointer changed (/topic,
// /home, park, close, the topic tools): every Main follows its chat.
func (g *Gateway) threadsPointerMoved() {
	svc := g.threadsActive()
	if svc == nil {
		return
	}
	ctx := context.Background()
	mains, err := svc.store.Mains(ctx)
	if err != nil {
		g.logger.Warn("threads: Main threads not refreshed", "error", err)
		return
	}
	for _, t := range mains {
		g.refreshMain(ctx, t)
	}
}

// threadMainChat returns Main's chat when a threads.v1 connection sends to
// its principal's Main session (current or home): the message and its
// commands then act on Main's chat, whichever device or token sent it.
func (g *Gateway) threadMainChat(client *Client, sessionKey string) (channelID, userID string, ok bool) {
	if sessionKey == "" || !client.ThreadsCapable() {
		return "", "", false
	}
	svc := g.threadsActive()
	if svc == nil {
		return "", "", false
	}
	p := client.TurnPrincipal()
	t, err := svc.store.Get(context.Background(), p.ID, threads.MainID)
	if err != nil || (t.SessionKey != sessionKey && t.HomeSessionKey != sessionKey) {
		return "", "", false
	}
	channelID, userID, ok = g.mainChat(t)
	if !ok {
		return "", "", false
	}
	// The owner may act as any non-member user; a member's chat is always
	// its own principal user, which mainChat returns for its Main.
	if p.IsMember() && userID != wsIdentity(client) {
		return "", "", false
	}
	return channelID, userID, true
}

// sessionThreadPrincipal is the principal a thread on s belongs to: the
// session's recorded principal, else the connection's.
func sessionThreadPrincipal(client *Client, s *sessions.Session) principal.Principal {
	if sp, rec := sessionPrincipal(s); rec {
		return sp
	}
	return client.TurnPrincipal()
}

package gateway

import (
	"context"
	"errors"

	"conduit/internal/principal"
	"conduit/internal/sessions"
	"conduit/internal/threads"
)

// Main: one shared thread per principal (owner decision 2).
//
// Choosing it (review M2, deterministic and losing nothing): when the
// principal first syncs, Main is the principal's most recently active home
// chat session (channel "tui_<client name>", across all of its tokens'
// names; sessions with messages first; never a Telegram chat or a session
// made by session_switch create), whichever device connects first. Every
// other home session of the principal that has messages becomes an
// ordinary thread "Main (<client name>)" in the same transaction (open
// while there is room, archived beyond the cap), so each device's old main
// conversation is still there. Once chosen, Main is stable: it only follows
// its chat's topic pointer.
//
// Following: Main's row points at the session a keyless chat of its chat
// resolves to (the home session, or the topic /topic switched to). A
// threads.v1 connection's chat or command in Main acts on Main's chat
// (threadMainChat), so /topic and /home from any device move Main for all.

// mainChatFor returns the chat (channel, user) of a connection's own home.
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
	var h *sessions.Session
	if p.IsMember() {
		h, err = g.sessions.GetOrCreatePrincipalSession(userID, channelID, p.ID, false)
	} else {
		h, err = g.sessions.GetOrCreateSession(userID, channelID)
	}
	if err != nil {
		return "", "", err
	}
	return s.Key, h.Key, nil
}

// ensureMainLocked makes sure the connection's principal has a Main on a
// live session: it chooses one the first time, re-resolves it after that.
// svc.mu is held. A move is delivered to every synced connection of the
// principal, this one included, with this connection's client name as by
// (the caller then sends this one a snapshot).
func (g *Gateway) ensureMainLocked(ctx context.Context, client *Client) error {
	svc := g.threadsSvc
	p := client.TurnPrincipal()
	cur, err := svc.store.Get(ctx, p.ID, threads.MainID)
	switch {
	case errors.Is(err, threads.ErrNotFound):
		return g.createMainLocked(ctx, client)
	case err != nil:
		return err
	}
	channelID, userID, ok := g.mainChat(cur)
	if !ok {
		channelID, userID = mainChatFor(client)
	}
	return g.moveMainLocked(ctx, p, channelID, userID, threadCause{by: client.ClientName()})
}

// createMainLocked chooses the principal's Main and registers its other
// home sessions as threads. svc.mu is held.
func (g *Gateway) createMainLocked(ctx context.Context, client *Client) error {
	svc := g.threadsSvc
	p := client.TurnPrincipal()
	homes, err := svc.store.HomeSessions(ctx, p.ID, wsIdentity(client))
	if err != nil {
		return err
	}
	channelID, userID := mainChatFor(client)
	if len(homes) > 0 && homes[0].MessageCount > 0 {
		channelID, userID = homes[0].ChannelID, homes[0].UserID
	}
	current, home, err := g.resolveMainSessions(p, channelID, userID)
	if err != nil {
		return err
	}
	var others []threads.HomeThread
	for _, h := range homes {
		if h.MessageCount == 0 || h.SessionKey == current || h.SessionKey == home {
			continue
		}
		title, ok := threads.CleanTitle("Main (" + h.UserID + ")")
		if !ok {
			title = "Main"
		}
		others = append(others, threads.HomeThread{SessionKey: h.SessionKey, Title: title})
	}
	if _, _, created, err := svc.store.CreateMain(ctx, p.ID, current, home, others); err != nil {
		return err
	} else if created {
		g.logger.Info("threads: Main chosen", "principal", p.ID, "former_homes_as_threads", len(others))
	}
	svc.reloadIndex(g)
	return nil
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
// delivers the put, stamped with cause, to every connection of p when it
// moved. svc.mu is held.
func (g *Gateway) moveMainLocked(ctx context.Context, p principal.Principal, channelID, userID string, cause threadCause) error {
	current, home, err := g.resolveMainSessions(p, channelID, userID)
	if err != nil {
		return err
	}
	t, rev, changed, err := g.threadsSvc.store.EnsureMain(ctx, p.ID, current, home)
	if err != nil {
		return err
	}
	if changed {
		g.deliverThreadPutByLocked(t, rev, cause)
	}
	return nil
}

// refreshMain re-resolves one Main row (its session is gone, or its chat's
// topic pointer moved). A move is stamped with ctx's cause (withThreadCause).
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
	if err := g.moveMainLocked(ctx, p, channelID, userID, threadCauseFrom(ctx)); err != nil {
		g.logger.Warn("threads: Main not moved", "principal", t.Principal, "error", err)
	}
}

// threadsPointerMoved is called after a topic pointer changed (/topic,
// /home, park, close, the topic tools): every Main follows its chat. ctx
// carries the causing connection for a command from a WebSocket client.
func (g *Gateway) threadsPointerMoved(ctx context.Context) {
	svc := g.threadsActive()
	if svc == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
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
	if ref, found := svc.ref(sessionKey); !found || !ref.Main || ref.Principal != p.ID {
		return "", "", false
	}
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

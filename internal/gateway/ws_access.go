package gateway

import (
	"strings"

	"conduit/internal/approval"
	"conduit/internal/principal"
	"conduit/internal/sessions"
)

// WebSocket access control by token role (conduit-31jg.67, conduit-31jg.55).
//
// Any valid token used to count as the human: it could open any session by
// key (including Telegram history), act as any user ID from the message,
// and approve owner actions — together that let an automation token approve
// an owner-account email send on the owner's Telegram session. Owner-role
// tokens keep that reach; every other client is confined to sessions whose
// user is its own token identity, is pinned to that identity, and runs
// non-interactive turns that can neither prompt for nor grant approval.

// wsAutomationSource labels non-owner WebSocket turns for approvals and logs.
const wsAutomationSource = "websocket_automation"

// wsIdentity is the user ID a client acts as when it names none.
func wsIdentity(client *Client) string {
	if client.UserID != "" {
		return client.UserID
	}
	return client.Role // fall back to client name
}

// wsUserID resolves the user ID for a request that may name one. Owners may
// act as any user; other clients may only name their own identity. ok is
// false when a non-owner names someone else.
func wsUserID(client *Client, requested string) (userID string, ok bool) {
	own := wsIdentity(client)
	if requested == "" || requested == own {
		return own, true
	}
	// A member's identity ("principal:m_x") is that member's alone: not
	// even the owner acts as, lists or creates sessions for it.
	if strings.HasPrefix(requested, memberUserPrefix) {
		return "", false
	}
	if client.Owner {
		return requested, true
	}
	return "", false
}

// wsCanAccessSession reports whether client may read or act on s. A
// member's session is open only to that member's connections, the owner's
// included out (multi-user design AUTO-1); a member's connection opens only
// its own sessions.
func wsCanAccessSession(client *Client, s *sessions.Session) bool {
	if s == nil {
		return client.Owner
	}
	cp := client.TurnPrincipal()
	sp, rec := sessionPrincipal(s)
	if rec && sp.IsMember() && sp != cp {
		return false
	}
	if cp.IsMember() {
		// Their topics are the same in all their chats, so one begun in
		// Telegram opens here too.
		return (s.UserID == wsIdentity(client) && (!rec || sp == cp)) || (rec && sp == cp && isTopicSessionKey(s.Key))
	}
	return client.Owner || s.UserID == wsIdentity(client)
}

// wsTurnOrigin returns how a turn started by client is marked for
// approvals: interactive (the client is prompted and may approve) for
// owners, non-interactive for everyone else so owner-account actions fail
// closed instead of prompting a script.
func (g *Gateway) wsTurnOrigin(client *Client, session *sessions.Session, userID string) (*approval.Origin, string) {
	// A member is a live human too: their turns are interactive, prompts go
	// to their own connection, and only they can answer them (approval
	// tickets are bound to the requesting principal).
	if !client.Owner && !client.TurnPrincipal().IsMember() {
		return nil, wsAutomationSource
	}
	return &approval.Origin{
		Source: wsApprovalSource, ChannelID: session.ChannelID, UserID: userID,
		SessionKey: session.Key, Notify: g.wsApprovalNotifier(client, session.Key),
	}, ""
}

// TurnPrincipal is who a turn started by client acts for, resolved from the
// token at connect and never from a frame: the owner for owner-role (and
// untagged) tokens, the token's member for member tokens, the system for
// every other token.
func (c *Client) TurnPrincipal() principal.Principal {
	if c.principal.IsMember() {
		return c.principal
	}
	if c.Owner {
		return principal.Owner
	}
	return principal.System
}

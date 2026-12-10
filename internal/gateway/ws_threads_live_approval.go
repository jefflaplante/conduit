package gateway

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"conduit/internal/approval"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/sessions"
)

// Approval fan-out (thread sync Phase 3): a turn's approval prompt is shown
// on every live connection of the same principal that has the session open;
// any of them may answer (the ticket is single use, so the first answer
// wins), and all of them are told it was answered and by whom. Nothing here
// crosses principals: the approval manager binds a reply to the ticket's
// principal, and every frame goes only to connections of that principal.

// liveApprovalMemory is how long a resolved code is remembered, so a late
// second answer from another device is answered instead of counted as a
// wrong code.
const liveApprovalMemory = 10 * time.Minute

// liveApprovals remembers who is answering a code and how recent codes
// were resolved.
type liveApprovals struct {
	mu       sync.Mutex
	by       map[string]string           // code -> answering client name
	resolved map[string]resolvedApproval // code -> outcome
}

type resolvedApproval struct {
	session   string
	principal string
	decision  string
	by        string
	at        time.Time
}

func (a *liveApprovals) setBy(code, by string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.by == nil {
		a.by = map[string]string{}
	}
	a.by[code] = by
}

// settle records a resolution and returns who answered.
func (a *liveApprovals) settle(code, session, principalID, decision string, now time.Time) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	by := a.by[code]
	delete(a.by, code)
	if a.resolved == nil {
		a.resolved = map[string]resolvedApproval{}
	}
	for c, r := range a.resolved {
		if now.Sub(r.at) > liveApprovalMemory {
			delete(a.resolved, c)
		}
	}
	a.resolved[code] = resolvedApproval{session: session, principal: principalID, decision: decision, by: by, at: now}
	return by
}

func (a *liveApprovals) recent(code string, now time.Time) (resolvedApproval, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	r, ok := a.resolved[code]
	if !ok || now.Sub(r.at) > liveApprovalMemory {
		return resolvedApproval{}, false
	}
	return r, true
}

// wsApprovalNotifier reaches a WebSocket chat client: the connection that
// started the turn and, for a prompt, the principal's other live
// connections that have the session open.
func (g *Gateway) wsApprovalNotifier(client *Client, sessionKey string) approval.Notifier {
	return func(ctx context.Context, n approval.Notice) error {
		if client == nil {
			return errors.New("no websocket client")
		}
		msg := &protocol.CommandResponse{
			BaseMessage: protocol.BaseMessage{
				Type:      protocol.TypeCommandResponse,
				ID:        fmt.Sprintf("approval_%d", time.Now().UnixNano()),
				Timestamp: time.Now(),
			},
			SessionKey: sessionKey,
			Command:    "approval",
			Response:   n.Text,
		}
		if n.Code == "" {
			g.sendToClient(client, msg) // a result or a refusal: for this connection
			return nil
		}
		msg.ApprovalCode = n.Code
		if lt := g.liveTurns().get(sessionKey); lt != nil && lt.starter == client {
			lt.deliver(msg) // numbered with the turn, mirrored and kept for catch-up
			return nil
		}
		if client.LiveCapable() {
			g.sendToClient(client, msg)
		} else {
			g.sendToClient(client, plain(msg))
		}
		for _, c := range g.liveWatchers(client.TurnPrincipal(), sessionKey, client) {
			cp := *msg
			cp.Mirror, cp.By = true, client.ClientName()
			g.sendToClient(c, &cp)
		}
		return nil
	}
}

// liveWatchers returns the live connections of p that have the session
// open, other than except.
func (g *Gateway) liveWatchers(p principal.Principal, key string, except *Client) []*Client {
	if g.ws == nil || key == "" {
		return nil
	}
	g.ws.ClientMu.RLock()
	defer g.ws.ClientMu.RUnlock()
	var out []*Client
	for _, c := range g.ws.Clients {
		if c != except && !c.Gone() && c.LiveCapable() && c.TurnPrincipal() == p && c.Watches(key) {
			out = append(out, c)
		}
	}
	return out
}

// liveApprovalReply prepares a live connection's approval reply: a code
// already resolved is answered with approval_resolved (handled: true); a
// pending ticket of the same principal in this session binds the reply to
// the ticket's chat and user, so any device of the principal can answer.
// It returns the inbound to hand to the manager.
func (g *Gateway) liveApprovalReply(client *Client, session *sessions.Session, in approval.Inbound) (approval.Inbound, bool) {
	if !client.LiveCapable() || g.approvals == nil {
		return in, false
	}
	_, code, ok := approval.ParseReply(in.Text)
	if !ok {
		return in, false
	}
	p := client.TurnPrincipal()
	if r, ok := g.liveAppr.recent(code, time.Now()); ok && r.session == session.Key && r.principal == p.ID {
		g.sendToClient(client, approvalResolvedFrame(session.Key, code, r.decision, r.by))
		return in, true
	}
	for _, t := range g.approvals.Pending(session.Key) {
		if t.Code == code && t.Principal == p.ID {
			in.ChannelID, in.UserID = t.ChannelID, t.UserID
			g.liveAppr.setBy(code, client.ClientName())
			break
		}
	}
	return in, false
}

// liveApprovalResolved tells the principal's live connections that have
// the session open how an approval ended (OnResolved).
func (g *Gateway) liveApprovalResolved(r approval.Resolution) {
	t := r.Ticket
	if t.SessionKey == "" || t.Code == "" {
		return
	}
	decision := protocol.ApprovalExpired
	switch r.Decision {
	case approval.DecisionApproved:
		decision = protocol.ApprovalApproved
	case approval.DecisionDenied:
		decision = protocol.ApprovalDenied
	}
	by := g.liveAppr.settle(t.Code, t.SessionKey, t.Principal, decision, time.Now())
	if decision == protocol.ApprovalExpired {
		by = ""
	}
	p, err := principal.Parse(t.Principal)
	if err != nil {
		return
	}
	for _, c := range g.liveWatchers(p, t.SessionKey, nil) {
		g.sendToClient(c, approvalResolvedFrame(t.SessionKey, t.Code, decision, by))
	}
}

func approvalResolvedFrame(key, code, decision, by string) *protocol.ApprovalResolved {
	now := time.Now()
	return &protocol.ApprovalResolved{
		BaseMessage:  protocol.BaseMessage{Type: protocol.TypeApprovalResolved, ID: fmt.Sprintf("ar_%d", now.UnixNano()), Timestamp: now},
		SessionKey:   key,
		ApprovalCode: code,
		Decision:     decision,
		By:           by,
	}
}

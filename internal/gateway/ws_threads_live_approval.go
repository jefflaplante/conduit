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
// any of them may answer (the approval manager binds exactly one reply and
// tells the others how the ticket stands), all of them are told how it
// ended and by whom, and the result notice goes to every connection that
// was shown the prompt. Nothing here crosses principals: the manager binds
// a reply to the ticket's principal, and every frame goes only to
// connections of that principal.

// approvalAudienceMax bounds how long a prompt's audience is kept when no
// resolution ever comes (a prompt that failed to register).
const approvalAudienceMax = approval.MaxTTL + approval.DefaultExecTimeout + approval.RecentMemory

// approvalAudience records which connections were shown each pending
// prompt, so its result notice reaches them all.
type approvalAudience struct {
	mu     sync.Mutex
	byCode map[string]*promptAudience
}

type promptAudience struct {
	clients map[*Client]bool
	at      time.Time
	// The prompt as it was first sent, for a live connection that opens
	// the session after the turn that asked has ended (rejoin): nil until
	// remembered, and forgotten once a "yes" binds the ticket.
	prompt    *protocol.CommandResponse
	key       string
	principal string
	by        string
}

func (g *Gateway) approvalAudience() *approvalAudience { return &g.liveAppr }

func (a *approvalAudience) add(code string, c *Client) {
	if code == "" || c == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entryLocked(code).clients[c] = true
}

// entryLocked returns code's entry, made when missing. Callers hold a.mu.
func (a *approvalAudience) entryLocked(code string) *promptAudience {
	if a.byCode == nil {
		a.byCode = map[string]*promptAudience{}
	}
	pa := a.byCode[code]
	if pa == nil {
		now := time.Now()
		for k, v := range a.byCode {
			if now.Sub(v.at) > approvalAudienceMax {
				delete(a.byCode, k)
			}
		}
		pa = &promptAudience{clients: map[*Client]bool{}, at: now}
		a.byCode[code] = pa
	}
	return pa
}

// remember keeps a prompt so a live connection of the same principal that
// opens the session later is shown it too (rejoinPrompts).
func (a *approvalAudience) remember(key, principalID, by string, msg *protocol.CommandResponse) {
	if msg == nil || msg.ApprovalCode == "" || key == "" {
		return
	}
	cp := *msg
	a.mu.Lock()
	defer a.mu.Unlock()
	pa := a.entryLocked(msg.ApprovalCode)
	pa.prompt, pa.key, pa.principal, pa.by = &cp, key, principalID, by
}

// close stops showing code's prompt to newcomers (a "yes" bound it); the
// audience is kept for the result notice.
func (a *approvalAudience) close(code string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if pa := a.byCode[code]; pa != nil {
		pa.prompt = nil
	}
}

// joinable returns the remembered prompts of session key for principal
// that c has not been shown, marking c as shown them.
func (a *approvalAudience) joinable(key, principalID string, c *Client, open map[string]bool) []*protocol.CommandResponse {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []*protocol.CommandResponse
	for code, pa := range a.byCode {
		if pa.prompt == nil || pa.key != key || pa.principal != principalID || pa.clients[c] || !open[code] {
			continue
		}
		cp := *pa.prompt
		cp.Mirror, cp.By = true, pa.by
		out = append(out, &cp)
		pa.clients[c] = true
	}
	return out
}

// get returns the connections still open that were shown code's prompt.
func (a *approvalAudience) get(code string) []*Client {
	a.mu.Lock()
	defer a.mu.Unlock()
	pa := a.byCode[code]
	if pa == nil {
		return nil
	}
	var out []*Client
	for c := range pa.clients {
		if c.Gone() {
			delete(pa.clients, c)
			continue
		}
		out = append(out, c)
	}
	return out
}

// has reports whether c was shown code's prompt.
func (a *approvalAudience) has(code string, c *Client) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	pa := a.byCode[code]
	return pa != nil && pa.clients[c]
}

func (a *approvalAudience) drop(code string) {
	a.mu.Lock()
	delete(a.byCode, code)
	a.mu.Unlock()
}

// wsApprovalNotifier reaches a WebSocket chat client. For a turn's origin
// client is the connection that started it; for a reply's notices, the
// replier.
func (g *Gateway) wsApprovalNotifier(client *Client, sessionKey string) approval.Notifier {
	return func(ctx context.Context, n approval.Notice) error {
		if client == nil {
			return errors.New("no websocket client")
		}
		now := time.Now()
		msg := &protocol.CommandResponse{
			BaseMessage: protocol.BaseMessage{Type: protocol.TypeCommandResponse, ID: fmt.Sprintf("approval_%d", now.UnixNano()), Timestamp: now},
			SessionKey:  sessionKey,
			Command:     "approval",
			Response:    n.Text,
		}
		switch {
		case n.Kind == approval.NoticePrompt && n.Code != "":
			msg.ApprovalCode = n.Code
			// Phones that are not in front hear about it (push.go).
			g.pushApprovalPrompt(client.TurnPrincipal(), sessionKey, n)
			if !n.ExpiresAt.IsZero() {
				msg.ApprovalExpiresAt = n.ExpiresAt.UTC().Format(time.RFC3339)
			}
			// A device that opens the thread after the turn has ended
			// (a tapped notification) is shown it too (rejoinPrompts).
			g.approvalAudience().remember(sessionKey, client.TurnPrincipal().ID, client.ClientName(), msg)
			if lt := g.liveTurns().get(sessionKey); lt != nil && lt.starter == client && lt.deliver(msg) {
				return nil // numbered with the turn, mirrored and kept for catch-up
			}
			g.sendPromptOutsideTurn(client, sessionKey, msg)
		case n.Kind == approval.NoticeResult && n.Code != "":
			msg.ApprovalCode = n.Code
			g.sendApprovalResult(client, sessionKey, msg)
		case n.Kind == approval.NoticeAnswered && n.Code != "" && client.LiveCapable():
			g.sendToClient(client, approvalResolvedFrame(sessionKey, n.Code, resolvedDecision(n.Decision), n.By, n.Reason, n.Resolving))
		default:
			g.sendToClient(client, msg) // a refusal, or a notice for one connection
		}
		return nil
	}
}

// sendPromptOutsideTurn shows a prompt raised outside a live turn's
// delivery: to the starter (or, when it has gone, to heirs that may answer
// it) and to the principal's live connections that have the session open.
func (g *Gateway) sendPromptOutsideTurn(client *Client, key string, msg *protocol.CommandResponse) {
	p := client.TurnPrincipal()
	aud := g.approvalAudience()
	var to []*Client
	if !client.Gone() {
		to = append(to, client)
	} else {
		for _, c := range g.turnHeirs(client, key) {
			if approvalHeir(c, p) && !(c.LiveCapable()) {
				to = append(to, c)
			}
		}
	}
	for _, c := range to {
		if c.LiveCapable() {
			g.sendToClient(c, msg)
		} else {
			g.sendToClient(c, plain(msg))
		}
		aud.add(msg.ApprovalCode, c)
	}
	for _, c := range g.liveWatchers(p, key, client) {
		cp := *msg
		cp.Mirror, cp.By = true, client.ClientName()
		g.sendToClient(c, &cp)
		aud.add(msg.ApprovalCode, c)
	}
}

// rejoinPrompts shows c the approval prompts still waiting in session key
// that it was not shown: a live connection that opens the session after
// the turn that asked has ended (approvals do not hold a turn open), or
// that was away while it ran, would otherwise see only the prompt's text
// in the history and could not answer it with a card. Only the principal's
// own connections that may answer it (approvalHeir), only tickets the
// manager still holds, as mirror frames naming the asking client.
func (g *Gateway) rejoinPrompts(c *Client, key string) {
	if g.approvals == nil || c == nil || !c.LiveCapable() {
		return
	}
	p := c.TurnPrincipal()
	if !approvalHeir(c, p) {
		return
	}
	open := map[string]bool{}
	for _, t := range g.approvals.Pending(key) {
		if t.Principal == p.ID && t.Source == wsApprovalSource {
			open[t.Code] = true
		}
	}
	if len(open) == 0 {
		return
	}
	for _, msg := range g.approvalAudience().joinable(key, p.ID, c, open) {
		g.sendToClient(c, msg)
	}
}

// sendApprovalResult sends a ticket's result notice ("Approved (K7Q2) and
// done: ...", denied, expired, cancelled) to every connection that was
// shown its prompt and is still open and, when the starter has gone, to
// the heirs that may answer it. Live connections get the approval code.
func (g *Gateway) sendApprovalResult(client *Client, key string, msg *protocol.CommandResponse) {
	to := g.approvalAudience().get(msg.ApprovalCode)
	if client.Gone() {
		to = append(to, g.approvalHeirs(client, key)...)
	} else {
		to = append(to, client)
	}
	sent := map[*Client]bool{}
	for _, c := range to {
		if sent[c] {
			continue
		}
		sent[c] = true
		if c.LiveCapable() {
			g.sendToClient(c, msg)
		} else {
			g.sendToClient(c, plain(msg))
		}
	}
}

// approvalHeirs are the open connections that have the session open and
// may answer starter's approvals.
func (g *Gateway) approvalHeirs(starter *Client, key string) []*Client {
	var out []*Client
	for _, c := range g.turnHeirs(starter, key) {
		if approvalHeir(c, starter.TurnPrincipal()) {
			out = append(out, c)
		}
	}
	return out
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

// approvalReplyInbound prepares a WebSocket approval reply: it names the
// answering client (By, from its hello) and binds the reply to the chat
// and user of the pending ticket it answers when this connection may
// answer it. The rule is that whoever is shown a prompt may answer it, and
// nobody else: a live connection of the ticket's principal (it is shown
// the principal's prompts in the sessions it has open), or any connection
// that was shown this prompt (a non-live heir of a starter that left);
// in both cases an owner-role connection for the owner's ticket or the
// member's own connection for a member's (approvalHeir), never an
// automation token. Only tickets raised by a WebSocket turn are bound this
// way: a ticket asked on Telegram or the TUI is answered there.
func (g *Gateway) approvalReplyInbound(client *Client, session *sessions.Session, in approval.Inbound) approval.Inbound {
	in.By = client.ClientName()
	if g.approvals == nil {
		return in
	}
	_, code, ok := approval.ParseReply(in.Text)
	if !ok {
		return in
	}
	p := client.TurnPrincipal()
	if !approvalHeir(client, p) {
		return in
	}
	for _, t := range g.approvals.Pending(session.Key) {
		if t.Code != code || t.Principal != p.ID || t.Source != wsApprovalSource {
			continue
		}
		switch {
		case client.LiveCapable() || g.approvalAudience().has(code, client):
			in.ChannelID, in.UserID = t.ChannelID, t.UserID
		case wsIdentity(client) != t.UserID:
			// Not shown it: a threads.v1 connection writing in Main
			// acts on Main's chat, which must not make it the ticket's
			// user. It answers as itself (no match).
			in.UserID = wsIdentity(client)
		}
		break
	}
	return in
}

// wsApprovalSource is the Origin.Source of a WebSocket turn (wsTurnOrigin).
const wsApprovalSource = "websocket"

// liveApprovalResolved tells the principal's live connections that have
// the session open how an approval ended (OnResolved).
func (g *Gateway) liveApprovalResolved(r approval.Resolution) {
	t := r.Ticket
	if t.Code == "" {
		return
	}
	g.pushApprovalDone(t)
	defer g.approvalAudience().drop(t.Code)
	decision := resolvedDecision(r.Decision)
	by := r.By
	if decision == protocol.ApprovalExpired || r.Reason != "" {
		by = ""
	}
	g.sendApprovalState(t, approvalResolvedFrame(t.SessionKey, t.Code, decision, by, r.Reason, false))
}

// liveApprovalBound tells them a "yes" bound the ticket (OnBound): the
// prompt is no longer open, and the approved action is being carried out
// (resolving); the final frame follows from OnResolved.
func (g *Gateway) liveApprovalBound(r approval.Resolution) {
	if r.Ticket.Code == "" {
		return
	}
	g.approvalAudience().close(r.Ticket.Code)
	g.sendApprovalState(r.Ticket, approvalResolvedFrame(r.Ticket.SessionKey, r.Ticket.Code, protocol.ApprovalApproved, r.By, "", true))
}

// sendApprovalState sends an approval_resolved frame to the principal's
// live connections that have the session open: through the session's
// live turn while it runs, so the prompt leaves its catch-up buffer (a
// resolving state is kept there for joiners until the final frame) and
// the frame keeps the turn's order; otherwise directly.
func (g *Gateway) sendApprovalState(t approval.Ticket, frame *protocol.ApprovalResolved) {
	if t.SessionKey == "" {
		return
	}
	p, err := principal.Parse(t.Principal)
	if err != nil {
		return
	}
	if lt := g.liveTurns().get(t.SessionKey); lt != nil && lt.principal == p {
		lt.preCheck()
		lt.mu.Lock()
		if !lt.ended {
			lt.approvalResolvedLocked(t.Code, frame)
			lt.unlockAndFlush()
			return
		}
		lt.mu.Unlock()
	}
	for _, c := range g.liveWatchers(p, t.SessionKey, nil) {
		g.sendToClient(c, frame)
	}
}

func resolvedDecision(d approval.Decision) string {
	switch d {
	case approval.DecisionApproved:
		return protocol.ApprovalApproved
	case approval.DecisionDenied:
		return protocol.ApprovalDenied
	}
	return protocol.ApprovalExpired
}

func approvalResolvedFrame(key, code, decision, by, reason string, resolving bool) *protocol.ApprovalResolved {
	now := time.Now()
	return &protocol.ApprovalResolved{
		BaseMessage:  protocol.BaseMessage{Type: protocol.TypeApprovalResolved, ID: fmt.Sprintf("ar_%d", now.UnixNano()), Timestamp: now},
		SessionKey:   key,
		ApprovalCode: code,
		Decision:     decision,
		By:           by,
		Reason:       reason,
		Resolving:    resolving,
	}
}

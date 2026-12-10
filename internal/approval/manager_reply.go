package approval

import (
	"context"
	"fmt"
	"time"
)

// Answering, carrying out and ending tickets. A ticket ends exactly once:
// the reply that binds it (under m.mu) is the only one that acts, and the
// code is then remembered for RecentMemory, so a second answer, from
// another device or the loser of two answers sent at once, is told how
// the ticket stands instead of being counted as a wrong code.

// RecentMemory is how long a resolved code is remembered after it ended.
// A code being carried out is remembered until its action finished, then
// for RecentMemory.
const RecentMemory = 10 * time.Minute

// maxRecent bounds the remembered codes; past it the oldest resolved ones
// go first (a code being carried out is never dropped).
const maxRecent = 4096

// Reasons a ticket is denied without a human "no" (Resolution.Reason).
const (
	ReasonTurnStopped       = "turn_stopped"
	ReasonTooManyBadReplies = "too_many_bad_replies"
)

// recentCode is a code that is being carried out or was resolved.
type recentCode struct {
	session   string
	principal string
	decision  Decision
	resolving bool   // approved, action still running
	by        string // the answering client
	reason    string
	at        time.Time // when it was resolved (bound, while resolving)
}

// rememberLocked records how code ended (or that it is being carried
// out) and forgets codes resolved more than RecentMemory ago. Callers
// hold m.mu.
func (m *Manager) rememberLocked(code string, r *recentCode) {
	now := m.now()
	for c, e := range m.recent {
		if !e.resolving && now.Sub(e.at) > RecentMemory {
			delete(m.recent, c)
		}
	}
	for len(m.recent) >= maxRecent {
		oldest := ""
		for c, e := range m.recent {
			if !e.resolving && (oldest == "" || e.at.Before(m.recent[oldest].at)) {
				oldest = c
			}
		}
		if oldest == "" {
			break
		}
		delete(m.recent, oldest)
	}
	m.recent[code] = r
}

// recentLocked returns the remembered state of code for a reply in
// session by principalID. Callers hold m.mu.
func (m *Manager) recentLocked(code, session, principalID string) (recentCode, bool) {
	r := m.recent[code]
	if r == nil || r.session != session || r.principal != principalID {
		return recentCode{}, false
	}
	if !r.resolving && m.now().Sub(r.at) > RecentMemory {
		return recentCode{}, false
	}
	return *r, true
}

// HandleReply must be called by every human inbound path BEFORE the message
// is stored or queued for the model (i.e. before the per-session turn lock).
// It returns true when the message was an approval reply and has been fully
// consumed; the caller must then drop it. It never blocks on the model: an
// approved action runs in its own goroutine.
func (m *Manager) HandleReply(ctx context.Context, in Inbound) bool {
	if m == nil {
		return false
	}
	approve, code, ok := ParseReply(in.Text)
	if !ok {
		return false
	}
	rp := replyPrincipal(ctx, in)

	m.mu.Lock()
	p := m.pending[code]
	bound := p != nil &&
		p.ticket.SessionKey == in.SessionKey &&
		p.ticket.UserID == in.UserID &&
		p.ticket.ChannelID == in.ChannelID &&
		p.ticket.Principal == rp
	if !bound {
		// A code of this session and principal that is being carried out
		// or was recently resolved: the human (on another device, or the
		// slower of two answers) is told how it stands. It is not a guess,
		// so it never counts towards MaxBadReplies.
		if p == nil {
			if r, ok := m.recentLocked(code, in.SessionKey, rp); ok {
				m.mu.Unlock()
				m.log.Info("approval reply to a resolved code", "event", "approval.reply_after_resolution",
					"code", code, "session_key", in.SessionKey, "decision", string(r.decision), "resolving", r.resolving)
				m.notify(ctx, in.Notify, answeredNotice(code, r))
				return true
			}
		}
		m.rejectLocked(ctx, in, code) // unlocks m.mu
		return true
	}

	// Single use: remove before acting so a second reply can never re-run it.
	delete(m.pending, code)
	p.timer.Stop()
	delete(m.bad, in.SessionKey)
	expired := !m.now().Before(p.ticket.ExpiresAt)
	r := &recentCode{session: p.ticket.SessionKey, principal: p.ticket.Principal, at: m.now()}
	switch {
	case expired:
		r.decision = DecisionExpired
	case !approve:
		r.decision, r.by = DecisionDenied, in.By
	default:
		r.decision, r.by, r.resolving = DecisionApproved, in.By, true
		m.wg.Add(1) // under mu so Close cannot race Wait with this Add
	}
	p.by = r.by
	m.rememberLocked(code, r)
	m.mu.Unlock()

	switch {
	case expired:
		m.audit("approval.timeout", &p.ticket, p.action, "reason", "reply_after_expiry")
		m.notify(ctx, p.origin.Notify, resultNotice(p, DecisionExpired, "",
			fmt.Sprintf("Approval %s had expired. Nothing was done; ask the agent again if you still want this.", code)))
		m.resolved(Resolution{Ticket: p.ticket, Action: p.action, Decision: DecisionExpired})
	case !approve:
		m.audit("approval.denied", &p.ticket, p.action, "reason", "human_denied")
		m.notify(ctx, p.origin.Notify, resultNotice(p, DecisionDenied, "",
			fmt.Sprintf("Denied (%s): %s. Nothing was done.", code, p.action.Title)))
		m.resolved(Resolution{Ticket: p.ticket, Action: p.action, Decision: DecisionDenied, By: p.by})
	default:
		m.audit("approval.approved", &p.ticket, p.action)
		if m.cfg.OnBound != nil {
			m.cfg.OnBound(Resolution{Ticket: p.ticket, Action: p.action, Decision: DecisionApproved, By: p.by})
		}
		go m.run(p)
	}
	return true
}

// rejectLocked answers a reply that matches no ticket of this session,
// user and principal, and counts it; at MaxBadReplies every pending
// approval of the session is cancelled. Called with m.mu held; unlocks it.
func (m *Manager) rejectLocked(ctx context.Context, in Inbound, code string) {
	m.bad[in.SessionKey]++
	var revoked []*pending
	if m.bad[in.SessionKey] >= m.cfg.MaxBadReplies {
		for c, q := range m.pending {
			if q.ticket.SessionKey == in.SessionKey {
				q.timer.Stop()
				delete(m.pending, c)
				revoked = append(revoked, q)
				m.rememberLocked(c, &recentCode{session: q.ticket.SessionKey, principal: q.ticket.Principal,
					decision: DecisionDenied, reason: ReasonTooManyBadReplies, at: m.now()})
			}
		}
		delete(m.bad, in.SessionKey)
	}
	m.mu.Unlock()

	m.log.Warn("approval reply rejected", "event", "approval.reply_rejected",
		"code", code, "session_key", in.SessionKey, "channel_id", in.ChannelID,
		"user_id", in.UserID, "reason", "no pending approval bound to this code/session")
	msg := fmt.Sprintf("No pending approval matches code %s here (it may have expired or already been used). Nothing was approved.", code)
	if len(revoked) > 0 {
		msg += " Too many unmatched codes: all pending approvals in this session were cancelled."
	}
	m.notify(ctx, in.Notify, Notice{Text: msg, Kind: NoticeRejected})
	for _, q := range revoked {
		m.audit("approval.denied", &q.ticket, q.action, "reason", ReasonTooManyBadReplies)
		m.notify(m.base, q.origin.Notify, resultNotice(q, DecisionDenied, ReasonTooManyBadReplies,
			fmt.Sprintf("Cancelled (%s): %s. Too many unmatched approval codes in this conversation, so nothing was done.", q.ticket.Code, q.action.Title)))
		m.resolved(Resolution{Ticket: q.ticket, Action: q.action, Decision: DecisionDenied, Reason: ReasonTooManyBadReplies})
	}
}

func (m *Manager) run(p *pending) {
	defer m.wg.Done()
	ctx, cancel := context.WithTimeout(m.base, m.cfg.ExecTimeout)
	defer cancel()

	var (
		result string
		err    error
	)
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("approved action panicked: %v", r)
			}
		}()
		result, err = p.exec(ctx, p.ticket)
	}()

	// The action is over: a later answer is told the final state.
	m.mu.Lock()
	if r := m.recent[p.ticket.Code]; r != nil && r.resolving {
		r.resolving, r.at = false, m.now()
	}
	m.mu.Unlock()

	var text string
	if err != nil {
		m.audit("approval.execute_failed", &p.ticket, p.action, "error", err.Error())
		text = fmt.Sprintf("Approved (%s), but the action failed: %v", p.ticket.Code, err)
	} else {
		m.audit("approval.executed", &p.ticket, p.action)
		text = fmt.Sprintf("Approved (%s) and done: %s", p.ticket.Code, p.action.Title)
		if result != "" {
			text += "\n" + truncate(result, 500)
		}
	}
	m.notify(ctx, p.origin.Notify, resultNotice(p, DecisionApproved, "", text))
	m.resolved(Resolution{Ticket: p.ticket, Action: p.action, Decision: DecisionApproved, Result: result, Err: err, By: p.by})
}

func (m *Manager) expire(code, id string) {
	m.mu.Lock()
	p := m.pending[code]
	if p == nil || p.ticket.ID != id {
		m.mu.Unlock()
		return
	}
	delete(m.pending, code)
	m.rememberLocked(code, &recentCode{session: p.ticket.SessionKey, principal: p.ticket.Principal,
		decision: DecisionExpired, at: m.now()})
	m.mu.Unlock()

	m.audit("approval.timeout", &p.ticket, p.action, "reason", "ttl_elapsed")
	m.notify(m.base, p.origin.Notify, resultNotice(p, DecisionExpired, "",
		fmt.Sprintf("Approval %s expired without an answer. Nothing was done.", code)))
	m.resolved(Resolution{Ticket: p.ticket, Action: p.action, Decision: DecisionExpired})
}

// maxStopped bounds the remembered stopped turns; past it the oldest go.
const maxStopped = 1024

// RevokeTurn denies every pending approval the turn turnID asked for
// (reason, normally ReasonTurnStopped), on whatever channel it was asked,
// and refuses any approval the turn asks for afterwards. A stopped turn's
// approvals must not outlive it: the human stopped the work they belong
// to. Approvals already answered (an action being carried out) are not
// touched. It returns how many were revoked.
func (m *Manager) RevokeTurn(turnID, reason string) int {
	n, finish := m.StopTurn(turnID, reason)
	finish()
	return n
}

// StopTurn is RevokeTurn in two steps, for a caller that must close the
// tickets under its own lock (the turn runner, as it cancels the turn):
// the tickets are closed and the turn marked stopped before StopTurn
// returns (no reply binds them afterwards); finish sends the notices and
// OnResolved calls and must be called once, without the caller's lock.
// m.mu is taken alone and nothing is called under it.
func (m *Manager) StopTurn(turnID, reason string) (int, func()) {
	if m == nil || turnID == "" {
		return 0, func() {}
	}
	now := m.now()
	m.mu.Lock()
	for id, at := range m.stopped {
		if now.Sub(at) > MaxTTL {
			delete(m.stopped, id)
		}
	}
	for len(m.stopped) >= maxStopped {
		oldest, first := "", time.Time{}
		for id, at := range m.stopped {
			if oldest == "" || at.Before(first) {
				oldest, first = id, at
			}
		}
		delete(m.stopped, oldest)
	}
	m.stopped[turnID] = now
	var revoked []*pending
	for c, p := range m.pending {
		if p.ticket.TurnID == turnID {
			p.timer.Stop()
			delete(m.pending, c)
			revoked = append(revoked, p)
			m.rememberLocked(c, &recentCode{session: p.ticket.SessionKey, principal: p.ticket.Principal,
				decision: DecisionDenied, reason: reason, at: now})
		}
	}
	m.mu.Unlock()

	return len(revoked), func() {
		for _, p := range revoked {
			m.audit("approval.denied", &p.ticket, p.action, "reason", reason)
			m.notify(m.base, p.origin.Notify, resultNotice(p, DecisionDenied, reason,
				fmt.Sprintf("Cancelled (%s): %s. The request that asked for it was stopped, so nothing was done.", p.ticket.Code, p.action.Title)))
			m.resolved(Resolution{Ticket: p.ticket, Action: p.action, Decision: DecisionDenied, Reason: reason})
		}
	}
}

// resultNotice is how a ticket ended, for its origin.
func resultNotice(p *pending, d Decision, reason, text string) Notice {
	by := p.by
	if d == DecisionExpired || reason != "" {
		by = ""
	}
	return Notice{Text: text, Kind: NoticeResult, Code: p.ticket.Code, Decision: d, By: by, Reason: reason}
}

// answeredNotice tells a replier how a code they answered stands.
func answeredNotice(code string, r recentCode) Notice {
	text := ""
	switch {
	case r.resolving:
		text = fmt.Sprintf("Approval %s was already approved and is being carried out. Nothing more was done.", code)
	case r.decision == DecisionExpired:
		text = fmt.Sprintf("Approval %s had already expired. Nothing was done.", code)
	case r.reason == ReasonTurnStopped:
		text = fmt.Sprintf("Approval %s was cancelled when its request was stopped. Nothing was done.", code)
	default:
		text = fmt.Sprintf("Approval %s was already %s. Nothing more was done.", code, r.decision)
	}
	by := r.by
	if r.decision == DecisionExpired {
		by = ""
	}
	return Notice{Text: text, Kind: NoticeAnswered, Code: code, Decision: r.decision, Resolving: r.resolving, By: by, Reason: r.reason}
}

package gateway

import (
	"context"
	"errors"
	"time"

	"conduit/internal/ai"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/sessions"
	"conduit/internal/tools"
)

// Member turns (multi-user design 5.7 and 7, phase 1). Every entry point
// reaches the turn pipeline through TurnRunner.runLocked, so the checks
// here cover Telegram, WebSocket, TUI, wakes, sub-agents and turns that
// were queued before a member was disabled.

// turnMembers is the runner's view of the members registry.
type turnMembers interface {
	// AdmitMemberTurn returns member p's registry entry when p may run a
	// turn on model now (enabled, within budget, rate and model limits).
	AdmitMemberTurn(p principal.Principal, model string) (members.Member, error)
	// MemberTurnCost adds a finished turn's cost to p's ledger.
	MemberTurnCost(p principal.Principal, usd float64)
	// Audit records an audit line.
	Audit(e members.Event)
}

// errForeignSession refuses a turn whose principal is not the one the
// session belongs to, when either is a member: the owner does not act in
// a member's conversation and a member never acts in anyone else's.
var errForeignSession = errors.New("this conversation belongs to someone else")

// admitPrincipal runs before the user message is stored. For a member's
// turn it checks the registry and limits, puts the member's display name
// and tool-round cap on ctx, and wraps sink so the turn's cost and end are
// recorded. Owner and system turns pass unchanged unless they target a
// member's session.
func (r *TurnRunner) admitPrincipal(ctx context.Context, session *sessions.Session, req TurnRequest, sink TurnSink) (context.Context, TurnSink, error) {
	p, _ := principal.From(ctx)
	if stored, rec := sessionPrincipal(session); rec && stored != p && (stored.IsMember() || p.IsMember()) {
		r.logger.Warn("turn: refused, principal does not own the session", "session_key", session.Key,
			"principal", p.ID, "session_principal", stored.ID)
		if r.members != nil {
			r.members.Audit(members.Event{Event: members.EventTurnRefused, Principal: p.ID, SessionKey: session.Key, Reason: "foreign_session"})
		}
		return ctx, sink, errForeignSession
	}
	if !p.IsMember() {
		return ctx, sink, nil
	}
	if r.members == nil {
		return ctx, sink, errors.New(memberRefusalText(members.ErrUnreadable))
	}
	provider, override := session.Context["provider"], session.Context["model"]
	model := override
	if model == "" {
		model = r.ai.DefaultModel()
	}
	refuse := func(err error) (context.Context, TurnSink, error) {
		r.members.Audit(members.Event{Event: members.EventTurnRefused, Principal: p.ID, SessionKey: session.Key,
			Channel: req.ChannelID, Model: model, Reason: err.Error()})
		return ctx, sink, errors.New(memberRefusalText(err))
	}
	// An unpriced model's cost cannot be capped.
	if _, priced := r.ai.TurnCost(provider, override, ai.Usage{PromptTokens: 1}); !priced {
		return refuse(errUnpricedModel)
	}
	mem, err := r.members.AdmitMemberTurn(p, model)
	if err != nil {
		return refuse(err)
	}
	ctx = principal.WithDisplayName(ctx, mem.DisplayName)
	ctx = tools.WithMaxToolRounds(ctx, mem.Limits.Effective().MaxToolRounds)
	r.members.Audit(members.Event{Event: members.EventTurnStart, Principal: p.ID, SessionKey: session.Key,
		Channel: req.ChannelID, Model: model})
	return ctx, &memberTurnSink{TurnSink: sink, m: r.members, p: p, session: session.Key,
		channel: req.ChannelID, model: model, start: time.Now()}, nil
}

// memberTurnSink records a member turn's cost and end, whatever exit the
// pipeline takes.
type memberTurnSink struct {
	TurnSink
	m       turnMembers
	p       principal.Principal
	session string
	channel string
	model   string
	start   time.Time
}

func (s *memberTurnSink) Finish(ctx context.Context, res *TurnResult) {
	if res != nil {
		s.m.MemberTurnCost(s.p, res.RequestCost)
		e := members.Event{Event: members.EventTurnEnd, Principal: s.p.ID, SessionKey: s.session, Channel: s.channel,
			Model: s.model, CostUSD: res.RequestCost, DurationMS: time.Since(s.start).Milliseconds(),
			OK: members.Bool(res.Err == nil && !res.Cancelled && !res.Dropped)}
		if res.Usage != nil {
			e.Tokens = res.Usage.PromptTokens + res.Usage.CompletionTokens
		}
		s.m.Audit(e)
	}
	s.TurnSink.Finish(ctx, res)
}

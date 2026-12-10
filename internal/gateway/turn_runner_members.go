package gateway

import (
	"context"
	"errors"
	"sync"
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
	// turn on model now (enabled, trustworthy ledger, no other turn of p
	// running, within budget with a reserve, rate and model limits), and
	// the release of p's running slot.
	AdmitMemberTurn(p principal.Principal, model string) (members.Member, func(), error)
	// AdmitMemberSteer counts a message folded into p's running turn.
	AdmitMemberSteer(p principal.Principal) error
	// MemberOverBudget reports whether m is at a cap with running, the
	// cost so far of its turn in flight, added.
	MemberOverBudget(m members.Member, running float64) bool
	// OwnerSharing reports whether the owner's turns get the household
	// tools: the household has members (phase 3).
	OwnerSharing() bool
	// MemberTurnCost adds a turn's cost to p's ledger.
	MemberTurnCost(p principal.Principal, usd float64)
	// Audit records an audit line.
	Audit(e members.Event)
}

// errForeignSession refuses a turn whose principal is not the one the
// session belongs to, when either is a member: the owner does not act in
// a member's conversation and a member never acts in anyone else's.
var errForeignSession = errors.New("this conversation belongs to someone else")

// memberLimitReply ends a member's turn whose spend reached a cap between
// tool rounds; the rounds already run are charged.
const memberLimitReply = "I had to stop here: this account's spending limit has been reached."

// admitPrincipal runs before the user message is stored. For a member's
// turn it checks the registry and limits, takes the member's single
// running-turn slot, puts the display name, the tool-round cap, a call
// ledger and the mid-turn budget guard on ctx, and returns settle, which
// charges every metered call of the turn and frees the slot. The caller
// defers settle, so the charge happens however the turn ends (reply, error,
// /stop, panic). Owner and system turns pass unchanged unless they target
// a member's session.
func (r *TurnRunner) admitPrincipal(ctx context.Context, session *sessions.Session, req TurnRequest, sink TurnSink) (context.Context, TurnSink, func(), error) {
	p, _ := principal.From(ctx)
	if stored, rec := sessionPrincipal(session); rec && stored != p && (stored.IsMember() || p.IsMember()) {
		r.logger.Warn("turn: refused, principal does not own the session", "session_key", session.Key,
			"principal", p.ID, "session_principal", stored.ID)
		if r.members != nil {
			r.members.Audit(members.Event{Event: members.EventTurnRefused, Principal: p.ID, SessionKey: session.Key, Reason: "foreign_session"})
		}
		return ctx, sink, nil, errForeignSession
	}
	if !p.IsMember() {
		// Phase 3: the owner has the household tools once the household
		// has members; the system never does.
		if p.IsOwner() && r.members != nil {
			ctx = principal.WithSharing(ctx, r.members.OwnerSharing())
		}
		return ctx, sink, nil, nil
	}
	// A member's session must be recorded as the member's before anything
	// is stored in it (turnPrincipal stamps it; a failed write refuses).
	if _, rec := sessionPrincipal(session); !rec {
		return ctx, sink, nil, errors.New(memberRefusalText(members.ErrUnreadable))
	}
	if r.members == nil {
		return ctx, sink, nil, errors.New(memberRefusalText(members.ErrUnreadable))
	}
	provider, override := session.Context["provider"], session.Context["model"]
	model := override
	if model == "" {
		model = r.ai.DefaultModel()
	}
	refuse := func(err error) (context.Context, TurnSink, func(), error) {
		r.members.Audit(members.Event{Event: members.EventTurnRefused, Principal: p.ID, SessionKey: session.Key,
			Channel: req.ChannelID, Model: model, Reason: err.Error()})
		if isLedgerFault(err) {
			r.logger.Error("members: member turns refused until the spend ledger is fixed", "principal", p.ID, "error", err)
		}
		return ctx, sink, nil, errors.New(memberRefusalText(err))
	}
	// An unpriced model's cost cannot be capped.
	if _, priced := r.ai.TurnCost(provider, override, ai.Usage{PromptTokens: 1}); !priced {
		return refuse(errUnpricedModel)
	}
	mem, release, err := r.members.AdmitMemberTurn(p, model)
	if err != nil {
		return refuse(err)
	}
	ctx, calls := ai.WithCallLedger(ctx)
	calls.Add(req.IngestSideCalls) // metered at ingress, before this ledger existed
	ctx = principal.WithDisplayName(ctx, mem.DisplayName)
	// Phase 2: the member's memory tools and prompt sections exist only
	// when their registry entry turns memory on.
	// A guest never has memory (MemoryOn), whatever the entry says.
	ctx = principal.WithMemory(ctx, mem.MemoryOn())
	// Phase 3: the household tools and published notes exist only when
	// the member's sharing switch is on.
	ctx = principal.WithSharing(ctx, mem.Limits.Sharing)
	// Phase 4: the member's home screen, granted devices and Home tool
	// exist only when the member's home switch is on.
	ctx = principal.WithHome(ctx, mem.HomeOn())
	ctx = tools.WithMaxToolRounds(ctx, mem.Limits.Effective().MaxToolRounds)
	ctx = tools.WithRoundGuard(ctx, func() string {
		if r.members.MemberOverBudget(mem, calls.Usage().CostUSD) {
			return memberLimitReply
		}
		return ""
	})
	r.members.Audit(members.Event{Event: members.EventTurnStart, Principal: p.ID, SessionKey: session.Key,
		Channel: req.ChannelID, Model: model})
	ms := &memberTurnSink{TurnSink: sink, m: r.members, p: p, session: session.Key,
		channel: req.ChannelID, model: model, start: time.Now(), calls: calls, release: release}
	return ctx, ms, ms.settle, nil
}

// memberTurnSink charges a member turn and records its end exactly once,
// at Finish or at the deferred settle, whichever comes first.
type memberTurnSink struct {
	TurnSink
	m       turnMembers
	p       principal.Principal
	session string
	channel string
	model   string
	start   time.Time
	calls   *ai.SideCallLedger
	release func()

	mu      sync.Mutex
	settled bool
	result  *TurnResult
}

func (s *memberTurnSink) Finish(ctx context.Context, res *TurnResult) {
	s.mu.Lock()
	s.result = res
	s.mu.Unlock()
	s.settle()
	s.TurnSink.Finish(ctx, res)
}

// settle charges every metered call of the turn (whatever its outcome) and
// frees the member's running slot. Idempotent.
func (s *memberTurnSink) settle() {
	s.mu.Lock()
	if s.settled {
		s.mu.Unlock()
		return
	}
	s.settled = true
	res := s.result
	s.mu.Unlock()
	defer s.release()

	u := s.calls.Usage()
	s.m.MemberTurnCost(s.p, u.CostUSD)
	e := members.Event{Event: members.EventTurnEnd, Principal: s.p.ID, SessionKey: s.session, Channel: s.channel,
		Model: s.model, CostUSD: u.CostUSD, Tokens: u.PromptTokens + u.CompletionTokens,
		DurationMS: time.Since(s.start).Milliseconds(),
		OK:         members.Bool(res != nil && res.Err == nil && !res.Cancelled && !res.Dropped)}
	if res == nil {
		e.Reason = "aborted"
	}
	s.m.Audit(e)
}

// isLedgerFault reports a refusal the operator must fix.
func isLedgerFault(err error) bool {
	return errors.Is(err, members.ErrLedgerMissing) || errors.Is(err, members.ErrLedgerUnreadable) ||
		errors.Is(err, members.ErrLedgerWrite) || errors.Is(err, members.ErrUnreadable)
}

// admitSteer counts a member message about to be offered to a running
// turn against the member's turn rate. Without a registry it refuses.
func (r *TurnRunner) admitSteer(p principal.Principal) bool {
	if r.members == nil {
		return false
	}
	if err := r.members.AdmitMemberSteer(p); err != nil {
		r.members.Audit(members.Event{Event: members.EventTurnRefused, Principal: p.ID, Reason: "steer: " + err.Error()})
		return false
	}
	return true
}

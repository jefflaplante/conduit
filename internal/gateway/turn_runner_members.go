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
	// AdmitMemberTurn returns member p's registry entry and the turn's
	// model when p may run a turn now (enabled, trustworthy ledger, within
	// budget with a reserve, rate and model limits), and the release of
	// p's running slot. route picks the model for an entry. While another
	// turn of p runs it waits as w allows (members.Store.AdmitTurn).
	AdmitMemberTurn(ctx context.Context, p principal.Principal, route func(members.Member) (members.Route, error), w members.TurnWait) (members.Member, members.Route, func(), error)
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

// memberPluginSource is the part of turnMembers that knows members'
// plugins; without it their turns have none.
type memberPluginSource interface {
	MemberPlugins(ctx context.Context, p principal.Principal) ai.MemberPlugins
}

// memberSkillSource is the part that knows the skills shared with members;
// without it their turns have none.
type memberSkillSource interface {
	MemberSkills(m members.Member) []principal.SkillInfo
}

// errForeignSession refuses a turn whose principal is not the one the
// session belongs to, when either is a member: the owner does not act in
// a member's conversation and a member never acts in anyone else's.
var errForeignSession = errors.New("this conversation belongs to someone else")

// memberLimitReply ends a member's turn whose spend reached a cap between
// tool rounds; the rounds already run are charged.
const memberLimitReply = "I had to stop here: this account's spending limit has been reached."

// memberTurnWait bounds how long a member's turn waits for another of
// theirs (a variable for tests).
var memberTurnWait = members.MaxTurnWait

// admission is what admitPrincipal decided a turn runs with.
type admission struct {
	ctx     context.Context
	session *sessions.Session
	sink    TurnSink
	// settle charges a member's turn and frees the running slot; nil for
	// the owner and the system.
	settle func()
}

// admitPrincipal runs before the user message is stored. For a member's
// turn it checks the registry and limits, takes the member's single
// running-turn slot (waiting while another of their turns runs; noticed
// says the sender was already told the message is queued), puts the display
// name, the tool-round cap, a call ledger and the mid-turn budget guard on
// ctx and the member's own model on a copy of the session, and returns
// settle, which charges every metered call of the turn and frees the slot.
// The caller defers settle, so the charge happens however the turn ends
// (reply, error, /stop, panic). Owner and system turns pass unchanged
// unless they target a member's session.
//
// A wait that ended because the turn was stopped or the gateway drains
// returns an error that turnNeverRan recognizes: the turn is dropped like
// any other queued one.
func (r *TurnRunner) admitPrincipal(ctx context.Context, session *sessions.Session, req TurnRequest, sink TurnSink, noticed bool) (admission, error) {
	adm := admission{ctx: ctx, session: session, sink: sink}
	p, _ := principal.From(ctx)
	if stored, rec := sessionPrincipal(session); rec && stored != p && (stored.IsMember() || p.IsMember()) {
		r.logger.Warn("turn: refused, principal does not own the session", "session_key", session.Key,
			"principal", p.ID, "session_principal", stored.ID)
		if r.members != nil {
			r.members.Audit(members.Event{Event: members.EventTurnRefused, Principal: p.ID, SessionKey: session.Key, Reason: "foreign_session"})
		}
		return adm, errForeignSession
	}
	if !p.IsMember() {
		// Phase 3: the owner has the household tools once the household
		// has members; the system never does.
		if p.IsOwner() && r.members != nil {
			adm.ctx = principal.WithSharing(ctx, r.members.OwnerSharing())
		}
		return adm, nil
	}
	// A member's session must be recorded as the member's before anything
	// is stored in it (turnPrincipal stamps it; a failed write refuses).
	if _, rec := sessionPrincipal(session); !rec {
		return adm, errors.New(memberRefusalText(members.ErrUnreadable))
	}
	if r.members == nil {
		return adm, errors.New(memberRefusalText(members.ErrUnreadable))
	}
	route := func(m members.Member) (members.Route, error) {
		m = withModelChoice(r.ai, m, session)
		adm.session = withMemberModel(r.ai, session, m)
		return checkMemberRoute(r.ai, m, adm.session)
	}
	waitOver := func() {}
	mem, rt, release, err := r.members.AdmitMemberTurn(ctx, p, route, members.TurnWait{
		Max: memberTurnWait,
		Stop: func() error {
			if req.ScheduledJob == "" && r.draining != nil && r.draining() {
				return errTurnDraining
			}
			return nil
		},
		Waiting: func() {
			r.logger.Info("turn waits for another turn of this member", "session_key", session.Key, "principal", p.ID)
			if !noticed {
				sink.Queued(ctx)
			}
			waitOver = ai.Waiting(ctx, ai.WaitOwnChat)
		},
	})
	waitOver()
	if err != nil {
		if turnNeverRan(err) {
			return adm, err
		}
		r.members.Audit(members.Event{Event: members.EventTurnRefused, Principal: p.ID, SessionKey: session.Key,
			Channel: req.ChannelID, Model: rt.Model, Reason: err.Error()})
		switch {
		case isLedgerFault(err):
			r.logger.Error("members: member turns refused until the spend ledger is fixed", "principal", p.ID, "error", err)
		case errors.Is(err, errMemberModel):
			r.logger.Error("members: member turns refused until their model is fixed (conduit member set --model)", "principal", p.ID, "error", err)
		}
		return adm, errors.New(memberRefusalText(err))
	}
	mem = withModelChoice(r.ai, mem, session) // the choice has no fallback either
	ctx = ai.WithFallbackGate(ctx, memberFallbackGate(r.ai, mem.Limits, func() bool {
		return !rt.Free || !r.members.MemberOverBudget(mem, mem.Limits.Effective().TurnReserveUSD)
	}))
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
	ctx = principal.WithReminders(ctx, mem.RemindersOn())
	ctx = principal.WithPhotos(ctx, photosOn(mem))
	// The plugins the owner switched on for them, and that they accepted
	// where that is needed (member_plugins.go).
	if mp, ok := r.members.(memberPluginSource); ok {
		ctx = ai.WithMemberPlugins(ctx, mp.MemberPlugins(ctx, p))
	}
	if ms, ok := r.members.(memberSkillSource); ok {
		ctx = principal.WithSkills(ctx, ms.MemberSkills(mem))
	}
	ctx = tools.WithMaxToolRounds(ctx, mem.Limits.Effective().MaxToolRounds)
	ctx = tools.WithRoundGuard(ctx, func() string {
		// A turn on a free model goes on however the budget stands, until
		// something in it (a picture, a fallback) did cost money.
		cost := calls.Usage().CostUSD
		if (cost > 0 || !rt.Free) && r.members.MemberOverBudget(mem, cost) {
			return memberLimitReply
		}
		return ""
	})
	r.members.Audit(members.Event{Event: members.EventTurnStart, Principal: p.ID, SessionKey: session.Key,
		Channel: req.ChannelID, Model: rt.Model})
	ms := &memberTurnSink{TurnSink: sink, m: r.members, p: p, session: session.Key,
		channel: req.ChannelID, model: rt.Model, start: time.Now(), calls: calls, release: release}
	adm.ctx, adm.sink, adm.settle = ctx, ms, ms.settle
	return adm, nil
}

// turnNeverRan reports whether an admission error means the turn was
// dropped while it waited (stopped, or the gateway is shutting down)
// rather than refused.
func turnNeverRan(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errTurnDraining)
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

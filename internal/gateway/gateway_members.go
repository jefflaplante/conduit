package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"conduit/internal/config"
	"conduit/internal/datadir"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/sessions"
	"conduit/internal/tools/types"
)

// Household members (multi-user design, phase 1): the gateway side of the
// members registry. Members come only from <data_dir>/members/members.json,
// written by `conduit member`; with no such file every check below is a
// no-op for owner and system work and refuses member work, and nothing is
// created on disk (NULL-1).

// initMembers opens the members store and the member audit log. Neither
// reads nor creates anything until used.
func initMembers(cfg *config.Config, logger *slog.Logger) (*members.Store, *members.Auditor) {
	dd, err := datadir.New(cfg.DataDir)
	if err != nil {
		// Without a data directory there can be no members: a member
		// principal is refused everywhere (nil store).
		logger.Warn("members: no data dir; member access is off", "component", "members", "error", err)
		return nil, nil
	}
	store := members.NewStore(dd.Root())
	audit := members.NewAuditor(filepath.Join(dd.Root(), "logs"))
	return store, audit
}

// memberRefusal returns why p may not act now, or nil. Only members are
// checked; the owner and the system always pass. A gateway without a
// members store refuses every member.
func (g *Gateway) memberRefusal(p principal.Principal) error {
	if !p.IsMember() {
		return nil
	}
	_, err := g.members.Check(p.ID)
	return err
}

// memberFor returns the registry entry of member p when p may act now.
func (g *Gateway) memberFor(p principal.Principal) (members.Member, error) {
	if !p.IsMember() {
		return members.Member{}, fmt.Errorf("%s is not a member", p)
	}
	return g.members.Check(p.ID)
}

// hasMembers reports whether any member is registered (or the registry is
// unreadable, which counts as yes so owner-only gates fail closed).
func (g *Gateway) hasMembers() bool { return g.members.Any() }

// auditMember appends a member audit line; failures are logged only.
func (g *Gateway) auditMember(e members.Event) {
	if g.memberAudit == nil {
		return
	}
	if err := g.memberAudit.Record(e); err != nil && g.logger != nil {
		g.logger.Warn("members: audit write failed", "component", "members", "event", e.Event, "error", err)
	}
}

// sessionIsMembers reports whether session is recorded as a member's.
func sessionIsMembers(s *sessions.Session) bool {
	p, rec := sessionPrincipal(s)
	return rec && p.IsMember()
}

// isMemberSession reports whether the session with key is recorded as a
// member's. A session that cannot be read is not (callers use this to
// switch owner-only behaviour off, never to grant anything).
func (g *Gateway) isMemberSession(key string) bool {
	if g == nil || g.sessions == nil || key == "" {
		return false
	}
	s, err := g.sessions.GetSession(key)
	if err != nil || s == nil {
		return false
	}
	return sessionIsMembers(s)
}

// foreignMemberSession reports whether target is a member's session that
// the principal in ctx is not: the owner's tools (SessionsSend, Find,
// session access) do not reach members' conversations (design AUTO-1).
func foreignMemberSession(ctx context.Context, target *sessions.Session) bool {
	sp, rec := sessionPrincipal(target)
	if !rec || !sp.IsMember() {
		return false
	}
	p, _ := principal.From(ctx)
	return p != sp
}

// gatewayMemberGate is the tools.MemberToolGate of the gateway: per-tool
// quotas from the member's limits, a fresh registry check (a member
// disabled mid-turn loses its tools at once), and the audit.
type gatewayMemberGate struct{ g *Gateway }

func (m gatewayMemberGate) AdmitMemberTool(_ context.Context, p principal.Principal, tool string) error {
	mem, err := m.g.memberFor(p)
	if err != nil {
		return err
	}
	return m.g.members.AdmitTool(mem, tool)
}

func (m gatewayMemberGate) RecordMemberTool(ctx context.Context, p principal.Principal, tool string, ok bool, reason string) {
	e := members.Event{Principal: p.ID, Tool: tool, OK: members.Bool(ok), SessionKey: types.RequestSessionKey(ctx)}
	e.Event = members.EventTool
	if reason != "" {
		e.Event, e.Reason = members.EventToolRefused, reason
	}
	m.g.auditMember(e)
}

// gatewayTurnMembers is the TurnRunner's view of the members registry.
type gatewayTurnMembers struct{ g *Gateway }

func (m gatewayTurnMembers) AdmitMemberTurn(p principal.Principal, model string) (members.Member, error) {
	mem, err := m.g.memberFor(p)
	if err != nil {
		return members.Member{}, err
	}
	if err := m.g.members.AdmitTurn(mem, model); err != nil {
		return mem, err
	}
	return mem, nil
}

func (m gatewayTurnMembers) MemberTurnCost(p principal.Principal, usd float64) {
	if err := m.g.members.AddCost(p.ID, usd); err != nil && m.g.logger != nil {
		m.g.logger.Warn("members: could not record spend", "component", "members", "principal", p.ID, "error", err)
	}
}

func (m gatewayTurnMembers) Audit(e members.Event) { m.g.auditMember(e) }

// memberRefusalText is what a refused member is told. Registry problems
// are not described (the member cannot fix them); limits are.
func memberRefusalText(err error) string {
	switch {
	case errors.Is(err, members.ErrDailyBudget), errors.Is(err, members.ErrMonthlyBudget),
		errors.Is(err, members.ErrTurnRate), errors.Is(err, members.ErrModel), errors.Is(err, errUnpricedModel):
		return err.Error()
	}
	return "this account cannot use the assistant right now"
}

// errUnpricedModel refuses a member turn on a model with no price: its
// cost could not be capped (design 5.7).
var errUnpricedModel = errors.New("that model has no price configured, so it is not available to members")

// memberCommands are the slash commands a member may use (phase 1): ones
// that act only on the member's own session. /topic and /home (topics are
// not member-scoped yet), /model and /provider (cost; members use the
// default model), /status and /cost (gateway-wide figures) and anything
// added later are refused.
var memberCommands = map[string]bool{
	"/reset": true, "/new": true, "/stop": true, "/help": true, "/commands": true,
	"/context": true, "/goodbye": true, "/end": true,
}

// memberCommandAllowed reports whether a member may run the slash command
// text. "/stop <sub-agent>" is refused (members have no sub-agents).
func memberCommandAllowed(text string) bool {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return false
	}
	if fields[0] == "/stop" && len(fields) > 1 {
		return false
	}
	return memberCommands[fields[0]]
}

// memberCommandRefusal is the reply to a refused member command.
const memberCommandRefusal = "That command is not available in this conversation."

// memberTurn reports whether ctx is a member's turn.
func memberTurn(ctx context.Context) bool {
	p, _ := principal.From(ctx)
	return p.IsMember()
}

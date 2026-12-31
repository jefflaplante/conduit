package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"conduit/internal/ai"
	"conduit/internal/config"
	"conduit/internal/datadir"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/sandbox"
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
	// Members' own files are off limits to the agent's file tools and,
	// best effort, to Bash, whatever allowed_paths says (phase 2). This
	// only records the path: nothing is created.
	sandbox.DenyTree(members.Dir(dd.Root()))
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

func (m gatewayTurnMembers) AdmitMemberTurn(ctx context.Context, p principal.Principal, route func(members.Member) (members.Route, error), w members.TurnWait) (members.Member, members.Route, func(), error) {
	// Close the memory of members who were disabled or removed since.
	m.g.memberStores.sweep()
	entry := func() (members.Member, members.Route, error) {
		mem, err := m.g.memberFor(p)
		if err != nil {
			return mem, members.Route{}, err
		}
		rt, err := route(mem)
		return mem, rt, err
	}
	return m.g.members.AdmitTurn(ctx, p.ID, entry, w)
}

func (m gatewayTurnMembers) AdmitMemberSteer(p principal.Principal) error {
	mem, err := m.g.memberFor(p)
	if err != nil {
		return err
	}
	return m.g.members.AdmitSteer(mem)
}

func (m gatewayTurnMembers) MemberOverBudget(mem members.Member, running float64) bool {
	return m.g.members.OverBudget(mem, running)
}

func (m gatewayTurnMembers) MemberTurnCost(p principal.Principal, usd float64) {
	if err := m.g.members.AddCost(p.ID, usd); err != nil && m.g.logger != nil {
		m.g.logger.Error("members: could not record spend; the member's turns are refused until the ledger can be written",
			"component", "members", "principal", p.ID, "error", err)
	}
}

func (m gatewayTurnMembers) MemberPlugins(ctx context.Context, p principal.Principal) ai.MemberPlugins {
	return m.g.memberPlugins.forTurn(ctx, p)
}

func (m gatewayTurnMembers) MemberSkills(mem members.Member) []principal.SkillInfo {
	return m.g.memberSkillList(mem)
}

func (m gatewayTurnMembers) Audit(e members.Event) { m.g.auditMember(e) }

func (m gatewayTurnMembers) OwnerSharing() bool { return m.g.household.sharingOn(principal.Owner) }

// memberRefusalText is what a refused member is told. Registry problems
// are not described (the member cannot fix them); limits are.
func memberRefusalText(err error) string {
	switch {
	case errors.Is(err, members.ErrDailyBudget), errors.Is(err, members.ErrMonthlyBudget),
		errors.Is(err, members.ErrTurnRate), errors.Is(err, members.ErrModel), errors.Is(err, errUnpricedModel),
		errors.Is(err, members.ErrBusy):
		return err.Error()
	case errors.Is(err, errMemberModel):
		return errMemberModel.Error() + "; ask whoever runs this assistant to check it"
	}
	return "this account cannot use the assistant right now"
}

// errUnpricedModel refuses a member turn on a model with no price: its
// cost could not be capped (design 5.7).
var errUnpricedModel = errors.New("that model has no price configured, so it is not available to members")

// memberCommands are the slash commands a member may use (phase 1): ones
// that act only on the member's own sessions, topics (topics_members.go)
// and choice of model (member_model_choice.go). /provider, /status and
// /cost (gateway-wide figures) and anything added later are refused.
var memberCommands = map[string]bool{
	"/topic": true, "/home": true, "/model": true,
	"/reset": true, "/new": true, "/stop": true, "/help": true, "/commands": true,
	"/context": true, "/goodbye": true, "/end": true, "/plugins": true, "/reflection": true, "/reminders": true,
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

// notForGuests are the member commands a guest does not have.
var notForGuests = map[string]bool{"/topic": true, "/home": true, "/model": true}

// isGuest reports whether m is a guest.
func isGuest(m members.Member) bool { return m.Kind == members.KindGuest }

// memberMayRun reports whether member p may run the slash command text.
func (g *Gateway) memberMayRun(p principal.Principal, text string) bool {
	return memberCommandAllowed(text) && !(notForGuests[strings.Fields(text)[0]] && g.memberIsGuest(p))
}

// memberCommandRefusal is the reply to a refused member command.
const memberCommandRefusal = "That command is not available in this conversation."

// memberTurn reports whether ctx is a member's turn.
func memberTurn(ctx context.Context) bool {
	p, _ := principal.From(ctx)
	return p.IsMember()
}

// resolveChatSessionFor picks the session for a channel message acting for
// p. An install without members, and the owner's chat whose session is the
// owner's, resolve exactly as before (resolveSessionForChat, topics
// included). A member's chat follows only the member's own topics
// (memberTopicFor) and always gets a session recorded for that member; a chat
// moved between principals (a pairing converted) starts a fresh session
// and the old one, which keeps its stamped principal, is not reused.
func (g *Gateway) resolveChatSessionFor(p principal.Principal, channelID, userID string) (*sessions.Session, string, error) {
	if p.IsMember() {
		s, notice, err := g.memberTopicFor(p, channelID, userID)
		if err != nil || s != nil {
			return s, notice, err
		}
		s, err = g.sessions.GetOrCreatePrincipalSession(userID, channelID, p.ID, false)
		return s, notice, err
	}
	s, notice, err := g.resolveSessionForChat(channelID, userID)
	if err != nil || !sessionIsMembers(s) {
		return s, notice, err
	}
	// The chat's latest session is a member's: the chat is now the
	// owner's (or the system's), so it gets its own session.
	s, err = g.sessions.GetOrCreatePrincipalSession(userID, channelID, p.ID, p.IsOwner())
	return s, "", err
}

// memberSessionCommands is the session_info command list for a member:
// sessionInfoCommands narrowed to memberCommands, and the two only members
// have (member_plugins_commands.go, member_reflection.go). /model is there
// for a member who has models to choose from.
func memberSessionCommands(guest, choice bool) []protocol.SessionCommand {
	var out []protocol.SessionCommand
	for _, c := range sessionInfoCommands {
		if name := strings.Fields(c.Name)[0]; memberCommands[name] && !(guest && notForGuests[name]) && (choice || name != "/model") {
			out = append(out, c)
		}
	}
	return append(out, protocol.SessionCommand{Name: "/plugins", Args: "[accept|withdraw|delete <name>]", Description: "Your plugins: list, start or stop one"},
		protocol.SessionCommand{Name: "/reflection", Args: "[on|off|delete]", Description: "The notes I keep by myself after a conversation"},
		protocol.SessionCommand{Name: "/reminders", Args: "[delete <number>]", Description: "Your reminders and scheduled tasks"})
}

// memberHelpText answers /help and /commands for member p.
func (g *Gateway) memberHelpText(p principal.Principal) string {
	if g.memberIsGuest(p) {
		return memberHelpBase
	}
	return memberHelpBase + memberHelpMore
}

const memberHelpMore = `
/topic - your topics; /topic <name> starts or opens one, each a conversation of its own
/home - back from a topic to the main conversation
/model - which model answers you here, and choosing another where you may`

const memberHelpBase = `Commands:
/new or /reset - start a fresh conversation (also when this one gets long)
/stop - stop the reply in progress
/context - how full this conversation is
/plugins - the plugins you have, and starting or stopping them, and signing in
/reflection - the notes I keep by myself after a conversation, and stopping them
/reminders - your reminders and scheduled tasks, and deleting them
/goodbye or /end - end this conversation`

// memberHelp reports whether text asks for help.
func memberHelp(text string) bool {
	f := strings.Fields(text)
	return len(f) > 0 && (f[0] == "/help" || f[0] == "/commands")
}

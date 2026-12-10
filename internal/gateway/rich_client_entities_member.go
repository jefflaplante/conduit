package gateway

import (
	"context"

	"conduit/internal/entities"
	"conduit/internal/principal"
	"conduit/internal/tools/types"
)

// A household member's view of home devices for the Home tool (multi-user
// design 6.4, phase 4). types.ToolServices.For hands a member's turn this
// view instead of the gateway itself (Gateway.HomeFor):
//
//   - list and get see only what the member is granted now
//     (memberEntityAllowed: grants, the entity's current tier and area,
//     the member active with home on); an ungranted id is answered
//     exactly like an id that does not exist, so the tool is no existence
//     oracle;
//   - a command is prepared only for a granted entity and never takes
//     the MQTT approval exemption (Exempt is false): every command needs
//     the member's own approval in their chat, which the Home tool asks
//     through the approval primitive bound to the member's session;
//   - execution checks the grant again (it may have been taken back while
//     the approval waited), runs as the member and is charged to the
//     member's hourly command limit right before it would run;
//   - every outcome is audited with the member's principal
//     (auditAgentEntity adds a principals.jsonl line).
//
// Locks, alarm panels, scenes and scripts are never granted
// (entities.NeverGrantable), so they are unknown to a member; disarm is
// refused to every agent anyway.

var _ types.MemberHomeProvider = (*Gateway)(nil)

// HomeFor implements types.MemberHomeProvider.
func (g *Gateway) HomeFor(p principal.Principal) types.HomeService {
	return memberHomeService{g: g, p: p}
}

type memberHomeService struct {
	g *Gateway
	p principal.Principal
}

var _ types.HomeService = memberHomeService{}

// notKnown is the answer for an id the member is not granted: the same
// code and text the commander gives for an id the registry does not know.
func notKnown(id string) error {
	return &entities.Error{Code: entities.CodeUnavailable, Msg: id + " is not known"}
}

func (m memberHomeService) allowed() func(string) bool { return m.g.memberEntityAllowed(m.p) }

// HomeEnabled: home devices run and the member's home is on.
func (m memberHomeService) HomeEnabled() bool {
	return m.g.homeEntities != nil && m.g.memberHomeOn(m.p)
}

// HomeStatus is the gateway's status with counts of the granted entities
// only.
func (m memberHomeService) HomeStatus() types.HomeStatus {
	if !m.HomeEnabled() {
		return types.HomeStatus{}
	}
	st := m.g.HomeStatus()
	st.Entities, st.Available, st.Controllable = 0, 0, 0
	for _, e := range m.HomeList(entities.Filter{}) {
		st.Entities++
		if e.Available {
			st.Available++
		}
		if e.Controllable {
			st.Controllable++
		}
	}
	return st
}

func (m memberHomeService) HomeList(f entities.Filter) []entities.Entity {
	allowed := m.allowed()
	if allowed == nil {
		return nil
	}
	var out []entities.Entity
	for _, e := range m.g.HomeList(f) {
		if allowed(e.ID) {
			out = append(out, e)
		}
	}
	return out
}

func (m memberHomeService) HomeGet(id string) (entities.Entity, bool) {
	if allowed := m.allowed(); allowed == nil || !allowed(id) {
		return entities.Entity{}, false
	}
	return m.g.HomeGet(id)
}

func (m memberHomeService) HomePrepare(cmd entities.Command) (types.HomePrepared, error) {
	if !entities.ValidID(cmd.Entity) {
		return m.g.HomePrepare(cmd) // the commander's own "invalid entity id"
	}
	if allowed := m.allowed(); allowed == nil || !allowed(cmd.Entity) {
		return types.HomePrepared{}, notKnown(cmd.Entity)
	}
	p, err := m.g.HomePrepare(cmd)
	p.Exempt = false
	return p, err
}

func (m memberHomeService) HomeExecute(ctx context.Context, p entities.Prepared, caller types.HomeCaller) entities.Result {
	caller.Principal = m.p.ID
	if allowed := m.allowed(); allowed == nil || !allowed(p.Command.Entity) {
		m.g.auditAgentEntity(p.Command.Entity, p.Command.Action, string(p.Tier), "not_granted", "not granted at execution", caller)
		return entities.Result{Code: entities.CodeUnavailable, Error: p.Command.Entity + " is not known"}
	}
	return m.g.homeExecute(ctx, p, caller, func() error {
		mem, err := m.g.memberFor(m.p)
		if err != nil {
			return err
		}
		return m.g.members.AdmitEntityCommand(mem)
	})
}

func (m memberHomeService) HomeAudit(entity, action string, tier entities.Tier, result, detail string, caller types.HomeCaller) {
	caller.Principal = m.p.ID
	m.g.HomeAudit(entity, action, tier, result, detail, caller)
}

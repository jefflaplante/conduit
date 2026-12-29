package gateway

import (
	"context"
	"fmt"

	"conduit/internal/approval"
	"conduit/internal/entities"
	"conduit/internal/members"
	"conduit/internal/policy"
	"conduit/internal/principal"
	"conduit/internal/tools/types"
)

// The Home tool's view of home devices: the gateway implements
// types.HomeService over the same registry, commander and audit as taps.
// The tool does the approval gating; here the frozen command is executed
// as OriginAgent with the identity it was approved for, so an approval
// given for one device never switches another (entities.Request.Identity).
//
// Every outcome is audited like a tap (auditEntityEvent, auditAgentEntity)
// with origin "agent": the turn's session key and origin go in the
// policy record's own session and origin fields, never in free text.

// homeAgentTool names agent decisions in the policy log.
const homeAgentTool = "Home"

var _ types.HomeService = (*Gateway)(nil)

// errHomeOff is the answer to every command while home devices are off.
var errHomeOff = &entities.Error{Code: entities.CodeUnavailable, Msg: "home devices are not enabled on this gateway"}

// HomeEnabled implements types.HomeService.
func (g *Gateway) HomeEnabled() bool { return g.homeEntities != nil }

// HomeStatus implements types.HomeService. It copies no entity.
func (g *Gateway) HomeStatus() types.HomeStatus {
	h := g.homeEntities
	if h == nil {
		return types.HomeStatus{}
	}
	st := types.HomeStatus{Enabled: true, ReadOnly: h.readOnly, Zigbee2MQTT: h.z2m != nil, MQTTUnused: !h.usesMQTT}
	if svc := g.actionMQTT.svc; svc != nil {
		st.Connected = svc.Status().Connected
	}
	if h.ha != nil {
		st.HomeAssistant = &types.HomeAssistantStatus{Connected: h.ha.src.Connected(), ReadOnly: h.ha.readOnly}
	}
	st.Entities, st.Available, st.Controllable = h.reg.Counts()
	if h.z2m != nil {
		st.DevicesAt = h.z2m.DevicesReceived()
	}
	return st
}

// HomeList implements types.HomeService.
func (g *Gateway) HomeList(f entities.Filter) []entities.Entity {
	if h := g.homeEntities; h != nil {
		return h.reg.List(f)
	}
	return nil
}

// HomeGet implements types.HomeService.
func (g *Gateway) HomeGet(id string) (entities.Entity, bool) {
	if h := g.homeEntities; h != nil {
		return h.reg.Get(id)
	}
	return entities.Entity{}, false
}

// HomePrepare implements types.HomeService. For a command the zigbee2mqtt
// source carries, the compiled topic is judged with the MQTT tool's own
// exemption check, so the Home tool never asks less than the MQTT tool
// would for the same publish. Any other source (Home Assistant, a
// mapping) has no topic and is never exempt: the tool always asks.
func (g *Gateway) HomePrepare(cmd entities.Command) (types.HomePrepared, error) {
	h := g.homeEntities
	if h == nil {
		return types.HomePrepared{}, errHomeOff
	}
	p, err := h.cmd.Prepare(cmd)
	out := types.HomePrepared{Prepared: p}
	if err != nil {
		return out, err
	}
	if h.z2m != nil && h.reg.SourceOf(p.Entity.ID) == h.z2m.Name() {
		msg, err := h.z2m.Compile(p.Entity, p.Command)
		if err != nil {
			return out, err
		}
		out.Topic = msg.Topic
		if svc := g.actionMQTT.svc; svc != nil {
			out.Exempt = !svc.Status().PublishNeedsApproval(msg.Topic)
		}
	}
	return out, nil
}

// HomeExecute implements types.HomeService. Do audits the outcome through
// auditEntityEvent, which recognises the agent by its Origin. A command
// to a scene, script or automation is refused unless the caller is approved and interactive.
func (g *Gateway) HomeExecute(ctx context.Context, p entities.Prepared, caller types.HomeCaller) entities.Result {
	return g.homeExecute(ctx, p, caller, nil)
}

// homeExecute is HomeExecute with the command's Admit hook (a member's
// own command limit; nil for the owner).
func (g *Gateway) homeExecute(ctx context.Context, p entities.Prepared, caller types.HomeCaller, admit func() error) entities.Result {
	h := g.homeEntities
	if h == nil {
		return entities.Result{Code: errHomeOff.Code, Error: errHomeOff.Msg}
	}
	if entities.Opaque(entities.DomainOf(p.Command.Entity)) && !(caller.Approved && caller.Interactive) {
		// A scene, script or automation is commanded only with a person's approval in a live
		// conversation. The Home tool already asks for it; this holds for
		// any other caller of HomeExecute too.
		g.auditAgentEntity(p.Command.Entity, p.Command.Action, string(p.Tier), "refused_unapproved", p.Command.Action+" without an approval in an interactive turn", caller)
		return entities.Result{Code: entities.CodeDenied, Error: "a scene, script or automation is operated only after the owner approves it in a live conversation; nothing was sent"}
	}
	if entities.AlwaysLocked(entities.DomainOf(p.Command.Entity)) && !(caller.Approved && caller.Interactive) {
		g.auditAgentEntity(p.Command.Entity, p.Command.Action, string(p.Tier), "refused_unapproved", p.Command.Action+" without an approval in an interactive turn", caller)
		return entities.Result{Code: entities.CodeDenied, Error: "a lock, a door or an alarm panel is operated only after the owner approves it in a live conversation; nothing was sent"}
	}
	if g.draining() {
		g.auditAgentEntity(p.Command.Entity, p.Command.Action, string(p.Tier), "draining", "", caller)
		return entities.Result{Code: entities.CodeUnavailable, Error: "the gateway is restarting; nothing was sent"}
	}
	ctx, cancel := context.WithTimeout(ctx, h.commandTimeout(p.Command.Entity, p.Command.Value))
	defer cancel()
	return h.cmd.Do(ctx, entities.Request{
		Origin: entities.OriginAgent, Command: p.Command, Identity: p.Identity, Caller: caller, Admit: admit,
		MemberLimits: admit != nil,
	})
}

// HomeAudit implements types.HomeService.
func (g *Gateway) HomeAudit(entity, action string, tier entities.Tier, result, detail string, caller types.HomeCaller) {
	if !entities.ValidID(entity) {
		entity = ""
	}
	if !validEntityAction(action) {
		action = ""
	}
	g.auditAgentEntity(entity, action, string(tier), result, detail, caller)
}

// agentAuditContext carries the turn's origin, session and principal into
// the policy record's own fields.
func agentAuditContext(c types.HomeCaller) context.Context {
	ctx := approval.WithNonInteractiveSession(context.Background(), c.Source, c.SessionKey)
	if c.Interactive {
		ctx = approval.WithInteractiveOrigin(context.Background(), approval.Origin{Source: c.Source, SessionKey: c.SessionKey})
	}
	return principal.With(ctx, callerPrincipal(c))
}

// callerPrincipal parses the HomeCaller's principal; anything unset or
// invalid is the system.
func callerPrincipal(c types.HomeCaller) principal.Principal {
	p, err := principal.Parse(c.Principal)
	if err != nil {
		return principal.System
	}
	return p
}

// auditAgentEntity is auditEntity for the agent: the same log line and
// policy record, with origin "agent", the turn's session key and source,
// and whether a human approved it. As there, the gateway's fields come
// first and unquoted and the entity id last and quoted; detail goes to the
// log line only.
func (g *Gateway) auditAgentEntity(entity, action, tier, result, detail string, c types.HomeCaller) {
	if p := callerPrincipal(c); p.IsMember() {
		g.auditMember(members.Event{Event: members.EventEntity, Principal: p.ID, Channel: "agent",
			SessionKey: c.SessionKey, Item: entity, Action: action, Tier: tier, Reason: result})
	}
	attrs := []any{
		"component", "home", "entity", entity, "action", action, "tier", tier, "result", result,
		"origin", entities.OriginAgent.String(), "source", c.Source, "session_key", c.SessionKey, "approved", c.Approved,
		"principal", callerPrincipal(c).ID,
	}
	if detail != "" {
		attrs = append(attrs, "detail", detail)
	}
	switch result {
	case "ok", "needs_approval":
		g.logger.Info("home entity command", attrs...)
	default:
		g.logger.Warn("home entity command", attrs...)
	}
	eng := g.actionMQTT.audit
	if eng == nil {
		return
	}
	if tier == "" {
		tier = "-"
	}
	shownAction := action
	if shownAction == "" {
		shownAction = "-"
	}
	purpose := fmt.Sprintf("result=%s action=%s tier=%s origin=agent approved=%t entity=%q",
		result, shownAction, tier, c.Approved, entity)
	eng.Observe(agentAuditContext(c), homeAgentTool, purpose,
		[]policy.Action{{Class: entityClass(entity, action), Target: entity}})
}

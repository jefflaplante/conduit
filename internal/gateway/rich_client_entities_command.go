package gateway

import (
	"context"
	"fmt"
	"time"

	"conduit/internal/entities"
	"conduit/internal/members"
	"conduit/internal/policy"
	"conduit/internal/protocol"
	"conduit/internal/tools/types"
)

// entity_command: a tap on an entity node's control, carried out without a
// turn. The order of checks:
//
//  1. home devices off: unavailable (nothing is configured to act on);
//  2. more than 20 frames at once, then 5 a second, on this connection:
//     rate_limited;
//  3. not an owner connection or a member's with home on and grants, or
//     no "entities" capability: denied (a member's tap also drops any
//     alarm code and is charged to the member's hourly command limit just
//     before it would run, entities.Request.Admit);
//  4. a malformed frame (request id, entity id, action, value shape and
//     size): invalid;
//  5. the gateway is draining: unavailable;
//  6. off the read loop, with the shown set computed now (for a member,
//     only what they are shown AND granted): an entity the client is not
//     shown goes straight to the commander, which answers not_shown
//     before it looks at anything else (an ungranted entity therefore
//     gets the same answer as one that does not exist);
//  7. the tool policy table for home.<domain>.<action>: deny refuses
//     (denied), ask refuses too (denied: a device control has no turn to
//     ask in; the user asks the assistant instead);
//  8. Commander.Do (availability, controllability, value, confirmation
//     or code, rate limits, publish), with a 3-second budget (5 seconds
//     for a Home Assistant entity, 9 for a Home Assistant scene, 20 for a
//     Home Assistant lock, cover, alarm panel or thermostat:
//     commandTimeout). Such a slow command (scenes included) has
//     its own per-connection bound of 4 and never runs inline on the read
//     loop: over it, it is refused rate_limited (trySlowControl). No answer
//     in time is unavailable with no_answer, audited "timeout_unknown"
//     (the device may have acted).
//
// The alarm code is only ever passed to Do: it is not logged, audited or
// kept. Steps 2 and 3 write nothing but a rate-limited debug line, so a
// client sending frames at line rate cannot flood the log or push real
// decisions out of the policy decision log; from step 4 on every refusal
// and outcome is audited (auditEntity), and step 2 bounds how often.

const (
	// entityCommandTimeout bounds one command, publish included (Home
	// Assistant's slow domains: haSlowCommandTimeout).
	entityCommandTimeout = 3 * time.Second
	// entityCommandTool names these decisions in the policy log.
	entityCommandTool = "entity_command"
)

func validEntityAction(a string) bool {
	for _, x := range protocol.EntityActions {
		if a == x {
			return true
		}
	}
	return false
}

// entityTap is one command and what is known about it for the reply, the
// log and the audit. Only validated fields are kept.
type entityTap struct {
	client    *Client
	requestID string // echoed; "" when the frame's was unusable
	entity    string // echoed; "" when the frame's was unusable
	action    string // "" when unusable
}

func (t entityTap) class() string { return entityClass(t.entity, t.action) }

func (g *Gateway) handleEntityCommand(client *Client, msg *protocol.EntityCommand) {
	tap := entityTap{client: client}
	if protocol.ValidEntityRequestID(msg.RequestID) {
		tap.requestID = msg.RequestID
	}
	if entities.ValidID(msg.Entity) {
		tap.entity = msg.Entity
	}
	if validEntityAction(msg.Action) {
		tap.action = msg.Action
	}
	h := g.homeEntities
	if h == nil {
		// Home devices are off: answer so the client can revert at once,
		// but record nothing (no feature, no decision).
		g.replyEntity(tap, entities.Result{Code: entities.CodeUnavailable, Error: "Home devices are not enabled on this gateway."})
		return
	}
	if !h.allowCommand(client) {
		h.quiet("entity_command rate-limited", client, "rate_limited")
		g.auditMemberTapRefusal(client, tap, "rate_limited")
		g.replyEntity(tap, entities.Result{Code: entities.CodeRateLimited, Error: "Too many requests; try again shortly."})
		return
	}
	member := client.TurnPrincipal().IsMember()
	if !client.EntitiesCapable() || !(client.Owner || member && g.memberEntitiesOn(client.TurnPrincipal())) {
		h.quiet("entity_command refused", client, "not an owner or granted member connection with the entities capability")
		g.auditMemberTapRefusal(client, tap, "denied")
		g.replyEntity(tap, entities.Result{Code: entities.CodeDenied, Error: "Not allowed."})
		return
	}
	value, err := msg.Validate()
	if err != nil {
		g.refuseEntity(tap, "", entities.CodeInvalid, "Invalid command.", err.Error())
		return
	}
	if g.draining() {
		g.refuseEntity(tap, "draining", entities.CodeUnavailable, "The gateway is restarting; nothing was sent.", "")
		return
	}
	req := entities.Request{
		Origin:       entities.OriginTap,
		Conn:         client.ID,
		Command:      entities.Command{Entity: tap.entity, Action: tap.action, Value: value},
		ConfirmToken: msg.ConfirmToken,
		Code:         msg.Code,
	}
	if member {
		// A member never sends an alarm code (alarms are never granted,
		// and the code must not even reach the commander's lockout), and
		// every command they run counts against their own hourly limit.
		req.Code = entities.NewSecret("")
		req.Admit = g.memberAdmit(client.TurnPrincipal(), tap.entity)
		req.MemberLimits = true
	}
	// The publish waits for the broker: off the read loop, bounded per
	// connection like other control frames. It finishes even if the
	// connection goes away, since the tap was already made.
	run := func() { g.runEntityCommand(h, tap, req) }
	if !h.slowCommand(tap.entity) {
		g.runControl("entity_command", client, run)
		return
	}
	if !g.trySlowControl("entity_command", client, run) {
		g.refuseEntity(tap, "busy", entities.CodeRateLimited, "Too many requests; try again shortly.",
			"too many slow home assistant commands in flight on this connection")
	}
}

func (g *Gateway) runEntityCommand(h *homeEntities, tap entityTap, req entities.Request) {
	if g.draining() {
		g.refuseEntity(tap, "draining", entities.CodeUnavailable, "The gateway is restarting; nothing was sent.", "")
		return
	}
	shown := g.commandableEntities(tap.client)
	req.Shown = shown.has
	if req.Shown(tap.entity) {
		switch g.entityPolicy(tap.client, tap.class(), tap.entity) {
		case policy.Deny:
			g.refuseEntity(tap, "policy_deny", entities.CodeDenied,
				"The tool policy does not allow this control; nothing was sent.", "tool policy: deny")
			return
		case policy.Ask:
			g.refuseEntity(tap, "policy_ask", entities.CodeDenied,
				"This device needs the assistant's approval under the tool policy: ask the assistant to do it.", "tool policy: ask")
			return
		}
	}
	// The client stops waiting after 10 s for a lock, cover or alarm
	// (3 s for its optimistic state); a slower answer is still sent, and
	// the state change arrives as entity_state either way.
	ctx, cancel := context.WithTimeout(context.Background(), h.commandTimeout(tap.entity, req.Command.Value))
	defer cancel()
	res := h.cmd.Do(ctx, req) // Do audits through auditEntityEvent
	if tap.client.Gone() {
		// The connection closed while Do ran: a token it issued now could
		// outlive the ForgetConn the close already did.
		h.cmd.ForgetConn(tap.client.ID)
		return
	}
	g.replyEntity(tap, res)
}

// refuseEntity answers a command the gateway refused before the commander
// and audits it. result defaults to the code.
func (g *Gateway) refuseEntity(tap entityTap, result, code, text, detail string) {
	if result == "" {
		result = code
	}
	g.auditEntity(tap.client, tap.entity, tap.action, "", result, detail)
	g.replyEntity(tap, entities.Result{Code: code, Error: text})
}

// replyEntity sends the entity_result for one command. Result.Internal is
// never sent (the audit line carries it).
func (g *Gateway) replyEntity(tap entityTap, r entities.Result) {
	g.sendToClient(tap.client, entityResultFrame(tap, r, time.Now()))
}

// entityResultFrame turns a Result into its entity_result. no_answer is
// sent only with ok false and code unavailable (contract v1.6): a Result
// that sets NoAnswer with any other outcome is sent without it, so a
// client never shows "may still have gone through" for an answer that is
// known.
func entityResultFrame(tap entityTap, r entities.Result, now time.Time) *protocol.EntityResult {
	return &protocol.EntityResult{
		BaseMessage:  protocol.BaseMessage{Type: protocol.TypeEntityResult, ID: fmt.Sprintf("er_%d", now.UnixNano()), Timestamp: now},
		RequestID:    tap.requestID,
		Entity:       tap.entity,
		OK:           r.OK,
		Code:         r.Code,
		Error:        r.Error,
		Needs:        r.Needs,
		Prompt:       r.Prompt,
		ConfirmToken: r.ConfirmToken,
		NoAnswer:     r.NoAnswer && !r.OK && r.Code == entities.CodeUnavailable && r.Needs == "",
	}
}

// auditEntityEvent is the commander's audit callback: it runs on the
// command's goroutine, inside Do.
func (g *Gateway) auditEntityEvent(ev entities.AuditEvent) {
	if ev.Origin == entities.OriginAgent {
		caller, _ := ev.Caller.(types.HomeCaller) // the zero caller still says "agent"
		action := ev.Action
		if !validEntityAction(action) {
			action = ""
		}
		g.auditAgentEntity(ev.Entity, action, string(ev.Tier), ev.Result, ev.Detail, caller)
		return
	}
	var client *Client
	if g.ws != nil && ev.Conn != "" {
		g.ws.ClientMu.RLock()
		client = g.ws.Clients[ev.Conn]
		g.ws.ClientMu.RUnlock()
	}
	if client == nil {
		client = &Client{ID: ev.Conn} // the connection closed meanwhile
	}
	action := ev.Action
	if !validEntityAction(action) {
		action = ""
	}
	g.auditEntity(client, ev.Entity, action, string(ev.Tier), ev.Result, ev.Detail)
}

// auditEntity writes the structured log line and the policy decision
// record for one command decision. No command value is ever passed here,
// so an alarm code cannot reach either. In the policy record the class is
// home.<domain>.<action>, the origin "tap", the target the entity id, and
// purpose starts with the outcome: the fields the gateway chooses come
// first and unquoted, the entity id and client name (chosen by others)
// last and quoted, so they cannot pose as gateway fields or push one past
// the engine's clip. detail (the underlying error, which may hold broker
// text) goes to the log line only.
func (g *Gateway) auditEntity(client *Client, entity, action, tier, result, detail string) {
	if p := client.TurnPrincipal(); p.IsMember() {
		g.auditMember(members.Event{Event: members.EventEntity, Principal: p.ID, Channel: "tap",
			SessionKey: client.SessionKey(), Item: entity, Action: action, Tier: tier, Reason: result})
	}
	attrs := []any{
		"component", "home", "entity", entity, "action", action, "tier", tier, "result", result,
		"client", client.ClientName(), "client_id", client.ID, "principal", client.TurnPrincipal().ID,
	}
	if detail != "" {
		attrs = append(attrs, "detail", detail)
	}
	switch result {
	case "ok", "needs_confirm", "needs_code":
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
	purpose := fmt.Sprintf("result=%s action=%s tier=%s entity=%q client=%q",
		result, shownAction, tier, entity, client.ClientName())
	eng.Observe(tapContext(client, client.SessionKey()), entityCommandTool, purpose,
		[]policy.Action{{Class: entityClass(entity, action), Target: entity}})
}

// auditMemberTapRefusal writes a member's tap that was refused before the
// commander to the member audit log (the log's per-member refusal budget
// bounds a member tapping in a loop). The owner's quiet refusals stay
// unaudited as before.
func (g *Gateway) auditMemberTapRefusal(client *Client, tap entityTap, reason string) {
	p := client.TurnPrincipal()
	if !p.IsMember() {
		return
	}
	g.auditMember(members.Event{Event: members.EventEntity, Principal: p.ID, Channel: "tap",
		SessionKey: client.SessionKey(), Item: tap.entity, Action: tap.action, Reason: reason})
}

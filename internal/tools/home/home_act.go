package home

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"conduit/internal/approval"
	"conduit/internal/entities"
	"conduit/internal/tools/approvalgate"
	"conduit/internal/tools/types"
)

// act sends one command. The rules, in order:
//
//  1. a malformed request (entity id, command, value) is refused;
//  2. disarm is refused: only a person with the code can disarm, in the
//     app (the commander refuses it for the agent as well);
//  3. the command is validated against the registry and frozen
//     (HomePrepare): unknown, offline or read-only devices and bad values
//     are refused, nothing is sent;
//  4. a scene, script or automation always needs approval and is refused
//     outright from a non-interactive turn, whatever its tier;
//     otherwise by tier: direct needs approval unless the turn is interactive AND
//     the MQTT tool would publish the same topic without asking
//     (HomePrepared.Exempt); confirm always needs approval; locked always
//     needs approval and is refused outright from a non-interactive turn
//     (cron, heartbeat, wake, sub-agent, MCP, automation token); a turn
//     resumed after a restart, though interactive, never takes the
//     exemption shortcut (liveTurn). The
//     exemption is the owner's choice for their own taps and the MQTT
//     tool; it never lets a turn without a person in it switch a device,
//     so from such a turn every command needs approval, which fails
//     closed there: a non-interactive Home act never executes anything;
//  5. approval goes through approvalgate exactly as for the MQTT tool: the
//     owner answers "YES <code>" in this chat; a non-interactive turn or
//     no approval channel fails closed. The prompt's text is the gateway's
//     own description (entities.Commander.Prepare), never model text;
//  6. what runs, now or after approval, is the frozen command for the
//     device it was checked against: if the id names another device by
//     then, or the device went offline, it is refused.
//
// Every outcome is audited with origin "agent" (HomeAudit here, or the
// commander's own audit inside HomeExecute). The commander's rate limits
// apply as to taps.

// maxValueKeys bounds a command value; the largest valid one has three.
const maxValueKeys = 8

func (t *Tool) act(ctx context.Context, args map[string]interface{}) *types.ToolResult {
	entity, command := stringArg(args, "entity"), stringArg(args, "command")
	if !entities.ValidID(entity) {
		return failure("invalid_parameter", "act needs `entity`: an entity id such as light.kitchen_ceiling",
			"action=list finds the ids.").WithParameter("entity", clip(entity))
	}
	value, err := valueArg(args)
	if err != nil {
		return failure("invalid_parameter", err.Error(), "action=describe lists the values each command takes.")
	}
	caller := callerFrom(ctx)
	if command == entities.ActionDisarm {
		t.svc.HomeAudit(entity, command, "", entities.CodeDenied, "disarm is never available to the agent", caller)
		return failure("denied", "NOT SENT: you can never disarm an alarm. Ask the user to disarm it themselves in the app, where it takes their code.",
			"Do not try another way (MQTT, a canvas action): it would be refused too.")
	}
	if !contains(agentCommands, command) {
		return failure("invalid_parameter", "act needs `command`: one of "+strings.Join(agentCommands, ", ")).
			WithParameter("command", clip(command)).WithAvailableValues(agentCommands)
	}

	p, err := t.svc.HomePrepare(entities.Command{Entity: entity, Action: command, Value: value})
	if err != nil {
		code := entities.CodeOf(err)
		t.svc.HomeAudit(entity, command, p.Tier, code, err.Error(), caller)
		return refusal(code, err.Error())
	}
	p.Command.Value = copyValue(p.Command.Value) // frozen: nobody else holds this map
	if !p.Entity.Available {
		t.svc.HomeAudit(entity, p.Command.Action, p.Tier, entities.CodeUnavailable, "offline", caller)
		return refusal(entities.CodeUnavailable, p.Text+" is offline")
	}

	if entities.Opaque(entities.DomainOf(p.Command.Entity)) {
		// A scene, script or automation does whatever its author made it do (a lock, a
		// door): whatever its tier, it always needs the owner's approval
		// and never runs from a turn without a person in it, so it never
		// reaches the exemption shortcut below.
		if !caller.Interactive {
			t.svc.HomeAudit(entity, p.Command.Action, p.Tier, "refused_noninteractive", p.Command.Action+" from "+caller.Source, caller)
			return failure("refused_noninteractive", fmt.Sprintf(
				"NOT SENT: %s operates a scene, script or automation, which you may do only in a live conversation with the owner, who approves it; this turn is not one (origin: %s). Do not retry from here.",
				p.Text, caller.Source))
		}
		return t.requestApproval(ctx, p, caller)
	}
	needsApproval := true
	switch p.Tier {
	case entities.TierLocked:
		if !caller.Interactive {
			t.svc.HomeAudit(entity, p.Command.Action, p.Tier, "refused_noninteractive", "locked tier from "+caller.Source, caller)
			return failure("refused_noninteractive", fmt.Sprintf(
				"NOT SENT: %s is a locked device (locks, doors, alarms). You may operate it only in a live conversation with the owner, who approves it; this turn is not one (origin: %s). Do not retry from here.",
				p.Text, caller.Source))
		}
	case entities.TierConfirm:
	default: // direct
		needsApproval = !(p.Exempt && liveTurn(ctx, caller))
	}
	if !needsApproval {
		return executed(p, t.svc.HomeExecute(ctx, p.Prepared, caller), false)
	}
	return t.requestApproval(ctx, p, caller)
}

// requestApproval freezes p and registers it for the owner's approval.
func (t *Tool) requestApproval(ctx context.Context, p types.HomePrepared, caller types.HomeCaller) *types.ToolResult {
	frozenValue, err := json.Marshal(p.Command.Value) // map keys sorted: canonical
	if err != nil {
		return failure("invalid_parameter", "the value cannot be encoded")
	}
	tier := string(p.Tier)
	op := approvalgate.Operation{
		Kind:  "home.act",
		Title: "Send to device: " + p.Text,
		Fields: []approval.Field{
			{Name: "Device command", Value: p.Text},
			{Name: "Tier", Value: tier},
		},
		Params: map[string]string{
			"entity": p.Command.Entity, "action": p.Command.Action, "value": string(frozenValue), "identity": p.Identity,
		},
		Audit:   map[string]string{"entity": p.Command.Entity, "action": p.Command.Action, "tier": tier},
		Summary: p.Text,
		Data:    map[string]interface{}{"entity": p.Command.Entity, "tier": tier, "requires_approval": true},
	}
	approved := caller
	approved.Approved = true
	// What runs after approval answers the person who approved (the
	// approval manager shows its Content to them); the model learns the
	// outcome from the session note and was told how to check below.
	res := approvalgate.Request(ctx, t.approver(), op, func(runCtx context.Context) (*types.ToolResult, error) {
		r := t.svc.HomeExecute(runCtx, p.Prepared, approved)
		if r.OK {
			return &types.ToolResult{Success: true, Content: "Command sent: " + p.Text + ". The device has not confirmed it yet."}, nil
		}
		return executed(p, r, true), nil
	})
	status, _ := res.Data["approval_status"].(string)
	if status == "pending" {
		res.Content += " Once approved, the command is only sent: check the device's state with action=get before telling the user it changed."
	}
	result := status
	if status == "pending" {
		result = "needs_approval"
	}
	t.svc.HomeAudit(p.Command.Entity, p.Command.Action, p.Tier, result, "", caller)
	return res
}

// liveTurn reports whether a person is in this turn now: an interactive
// origin that is not a wake. A turn resumed after a restart keeps the
// owner's interactive origin (so it may still ask them to approve), but
// nobody just asked for anything, so it never takes the exemption
// shortcut. Only the shortcut looks at this; how such turns are classified
// elsewhere is unchanged.
func liveTurn(ctx context.Context, caller types.HomeCaller) bool {
	if !caller.Interactive || caller.Source == types.WakeSourceRestartResume {
		return false
	}
	return types.WakeSource(ctx) == ""
}

func (t *Tool) approver() approval.Requester {
	if t.services == nil {
		return nil
	}
	return t.services.Approvals
}

// executed renders the commander's answer. It says what happened to the
// command, never that the device changed: only its next state says that.
func executed(p types.HomePrepared, r entities.Result, approved bool) *types.ToolResult {
	data := map[string]interface{}{"entity": p.Command.Entity, "action": p.Command.Action, "tier": string(p.Tier), "approved": approved}
	if r.OK {
		return &types.ToolResult{
			Success: true,
			Content: fmt.Sprintf("SENT: %s. The command went to the device; it has not confirmed anything yet. "+
				"Its new state arrives on its own: check with action=get in a few seconds before telling the user it changed.", p.Text),
			Data: data,
		}
	}
	if r.NoAnswer {
		res := failure("timeout_unknown", "NOT CONFIRMED (no answer in time): "+p.Text+" may or may not have happened.",
			"The device did not answer in time; it may still have acted. Check its state with action=get in a few seconds; do not retry automatically.")
		res.Data = data
		return res
	}
	res := refusal(r.Code, r.Error)
	res.Data = data
	return res
}

// refusal is a command that was not sent, with what to do about it.
func refusal(code, msg string) *types.ToolResult {
	switch code {
	case entities.CodeRateLimited:
		return failure(code, "NOT SENT (rate limited): "+msg,
			"Too many commands to this device or to all devices just now. Wait before trying again; do not retry in a loop.")
	case entities.CodeUnavailable:
		return failure(code, "NOT SENT (unavailable): "+msg,
			"The device is unknown, offline, or the broker is down. action=get shows whether it is available.")
	case entities.CodeNotControllable:
		return failure(code, "NOT SENT (not controllable): "+msg,
			"It is read-only: a sensor, a locked device not on the owner's allow list (home.control.allow), or nothing can send to it. You cannot change that; the owner can.")
	case entities.CodeInvalid:
		return failure(code, "NOT SENT (invalid): "+msg, "action=describe lists the commands and values each kind of device takes.")
	case entities.CodeDenied:
		return failure(code, "NOT SENT (denied): "+msg)
	}
	return failure(entities.CodeFailed, "NOT CONFIRMED (failed): "+msg,
		"The command may or may not have reached the device. Check its state with action=get; do not retry automatically.")
}

// valueArg reads the command value: an object, or JSON text of one.
// Absent or empty is no value.
func valueArg(args map[string]interface{}) (map[string]any, error) {
	raw, ok := args["value"]
	if !ok || raw == nil {
		return nil, nil
	}
	var v map[string]any
	switch x := raw.(type) {
	case map[string]interface{}:
		v = x
	case string:
		if strings.TrimSpace(x) == "" {
			return nil, nil
		}
		if err := json.Unmarshal([]byte(x), &v); err != nil {
			return nil, fmt.Errorf("value is text but not a JSON object")
		}
	default:
		return nil, fmt.Errorf("value must be an object, e.g. {\"brightness\": 40}")
	}
	if len(v) > maxValueKeys {
		return nil, fmt.Errorf("value has too many keys")
	}
	return v, nil
}

func copyValue(v map[string]any) map[string]any {
	if v == nil {
		return nil
	}
	out := make(map[string]any, len(v))
	for k, x := range v {
		out[k] = x // validated: numbers and strings only
	}
	return out
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

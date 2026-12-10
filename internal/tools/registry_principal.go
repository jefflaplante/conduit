package tools

import (
	"context"
	"fmt"

	"conduit/internal/principal"
	"conduit/internal/tools/types"
)

// Member tool enforcement (multi-user design, sections 5.3 and 7, phase 1).
//
// ExecuteTool is the one choke point for every tool call: the execution
// engine (single and parallel), the Code tool's inner calls (they go through
// executeSingle), Chain steps, the SRE correlator, the MCP server, skill
// bridges and the extension notice all reach a tool only through it. The
// check below runs there, before the enabled check, validation, the policy
// recorder or the tool itself, so a member's turn cannot run a tool outside
// principal.MemberTools whatever the model names, and a tool registered
// later is refused to members with no change here.

// MemberToolGate applies a member's per-tool limits and records member tool
// use in the member audit log. The gateway implements it; without one,
// members get the allowlist and no quotas.
type MemberToolGate interface {
	// AdmitMemberTool returns an error when p may not call tool now (a
	// daily quota is used up, the member was disabled).
	AdmitMemberTool(ctx context.Context, p principal.Principal, tool string) error
	// RecordMemberTool records one call outcome: ok, or refused with a
	// reason ("not_allowed", "limit").
	RecordMemberTool(ctx context.Context, p principal.Principal, tool string, ok bool, reason string)
}

// SetMemberToolGate installs the gate. Safe to call at any time.
func (r *Registry) SetMemberToolGate(g MemberToolGate) {
	r.mu.Lock()
	r.memberGate = g
	r.mu.Unlock()
}

// memberRefusal returns the result that refuses this call for a member's
// turn, or nil when the call may proceed (always nil for the owner and the
// system). It also returns the turn's principal and the gate, so the caller
// can record the outcome.
func (r *Registry) memberRefusal(ctx context.Context, name string) (*types.ToolResult, principal.Principal, MemberToolGate) {
	p, _ := principal.From(ctx)
	if !p.IsMember() {
		// Member-only tools (Notes) do not exist for the owner or the
		// system: their notes are the workspace's memory files.
		if principal.MemberOnly(name) {
			return types.NewErrorResult("tool_disabled",
				fmt.Sprintf("tool '%s' is only available in a household member's conversation", name)), p, nil
		}
		// The household tools (Shared, Relay) need the turn's sharing
		// switch: the owner's turns have it once the household has
		// members; the system's never do.
		if principal.IsSharingTool(name) && !principal.ToolAllowedIn(ctx, p, name) {
			return types.NewErrorResult("tool_disabled",
				fmt.Sprintf("tool '%s' is not available in this conversation", name)), p, nil
		}
		return nil, p, nil
	}
	r.mu.RLock()
	gate := r.memberGate
	r.mu.RUnlock()
	// Memory tools also need the member's memory switched on
	// (principal.WithMemory) and the household tools the member's
	// sharing switched on (principal.WithSharing), both set at turn
	// admission from the registry.
	if !principal.ToolAllowedIn(ctx, p, name) {
		if gate != nil {
			gate.RecordMemberTool(ctx, p, name, false, "not_allowed")
		}
		// No list of other tools: it would name the owner's tools.
		return types.NewErrorResult("tool_disabled",
			fmt.Sprintf("tool '%s' is not available in this conversation", name)), p, gate
	}
	if gate != nil {
		if err := gate.AdmitMemberTool(ctx, p, name); err != nil {
			gate.RecordMemberTool(ctx, p, name, false, "limit")
			return types.NewErrorResult("rate_limited", err.Error()), p, gate
		}
	}
	return nil, p, gate
}

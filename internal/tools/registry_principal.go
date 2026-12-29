package tools

import (
	"context"
	"fmt"

	"conduit/internal/policy"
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

// MemberPluginTools gives a member's own face of a plugin tool
// (docs/plugins.md, "Household members"). The gateway implements it and
// decides afresh at every call: the entry lets members in, this member is
// switched on, active, and has accepted where that is needed.
type MemberPluginTools interface {
	MemberPluginTool(ctx context.Context, p principal.Principal, name string) (types.Tool, bool)
}

// SetMemberPluginTools installs the provider; without one members have no
// plugin tools. Safe to call at any time.
func (r *Registry) SetMemberPluginTools(m MemberPluginTools) {
	r.mu.Lock()
	r.memberPlugins = m
	r.mu.Unlock()
}

// memberPluginTool is member p's tool called name, nil when they have
// none. The name must also be a plugin tool registered here, so a name
// refused for colliding with a built-in is refused to members too.
func (r *Registry) memberPluginTool(ctx context.Context, p principal.Principal, name string) types.Tool {
	r.mu.RLock()
	provider := r.memberPlugins
	_, isPlugin := r.tools[name].(interface{ Plugin() string })
	r.mu.RUnlock()
	if provider == nil || !isPlugin {
		return nil
	}
	if t, ok := provider.MemberPluginTool(ctx, p, name); ok {
		return t
	}
	return nil
}

// memberPolicy applies the tool policy to a member's plugin write. It is
// enforced here, unlike for the owner's own agent (observePolicy): deny
// refuses, and ask waits for the member's own approval.
func (r *Registry) memberPolicy(ctx context.Context, name string, tool types.Tool, args map[string]interface{}) *types.ToolResult {
	eng := r.policyEngine()
	c, ok := tool.(policy.Classifier)
	if eng == nil || !ok || eng.Mode() == policy.ModeOff {
		return nil
	}
	ask := false
	for _, res := range eng.Evaluate(ctx, c.ClassifyActions(ctx, args)) {
		switch res.Decision {
		case policy.Allow:
		case policy.Ask:
			ask = true
		default:
			return types.NewErrorResult("not_allowed", fmt.Sprintf("the household's rules do not allow '%s' here", name))
		}
	}
	if !ask {
		return nil
	}
	if a, ok := tool.(interface {
		ExecuteApproved(context.Context, map[string]interface{}) *types.ToolResult
	}); ok {
		return a.ExecuteApproved(ctx, args)
	}
	return types.NewErrorResult("not_allowed", fmt.Sprintf("the household's rules do not allow '%s' here", name))
}

// memberRefusal returns the result that refuses this call for a member's
// turn, or nil when the call may proceed (always nil for the owner and the
// system). It also returns the turn's principal and the gate, so the caller
// can record the outcome, and the member's own tool when name is one of
// their plugins'.
func (r *Registry) memberRefusal(ctx context.Context, name string) (*types.ToolResult, principal.Principal, MemberToolGate, types.Tool) {
	p, _ := principal.From(ctx)
	if !p.IsMember() {
		// One decision for the catalog and here (principal.ToolAllowedIn,
		// review L7): member-only tools (Notes) do not exist for the owner
		// or the system, and the household tools need the turn's sharing
		// switch (never the system's).
		if !principal.ToolAllowedIn(ctx, p, name) {
			msg := fmt.Sprintf("tool '%s' is not available in this conversation", name)
			if principal.MemberOnly(name) {
				msg = fmt.Sprintf("tool '%s' is only available in a household member's conversation", name)
			}
			return types.NewErrorResult("tool_disabled", msg), p, nil, nil
		}
		return nil, p, nil, nil
	}
	r.mu.RLock()
	gate := r.memberGate
	r.mu.RUnlock()
	// Memory tools also need the member's memory switched on
	// (principal.WithMemory) and the household tools the member's
	// sharing switched on (principal.WithSharing), both set at turn
	// admission from the registry.
	var own types.Tool
	if !principal.ToolAllowedIn(ctx, p, name) {
		own = r.memberPluginTool(ctx, p, name)
	}
	if own == nil && !principal.ToolAllowedIn(ctx, p, name) {
		if gate != nil {
			gate.RecordMemberTool(ctx, p, name, false, "not_allowed")
		}
		// No list of other tools: it would name the owner's tools.
		return types.NewErrorResult("tool_disabled",
			fmt.Sprintf("tool '%s' is not available in this conversation", name)), p, gate, nil
	}
	if gate != nil {
		if err := gate.AdmitMemberTool(ctx, p, name); err != nil {
			gate.RecordMemberTool(ctx, p, name, false, "limit")
			return types.NewErrorResult("rate_limited", err.Error()), p, gate, nil
		}
	}
	return nil, p, gate, own
}

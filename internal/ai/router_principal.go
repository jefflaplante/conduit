package ai

import (
	"context"

	"conduit/internal/principal"
	"conduit/internal/sessions"
)

// memberCatalog narrows the tool catalog sent to the model to the member
// allowlist when the work is a member's: the turn's principal, or the
// session's recorded principal (multi-user design, phase 1). A member's
// entries use the tool's member description and parameters when it has
// them (phase 2). The owner and the system get tools unchanged except
// that member-only tools (Notes) are left out, and so are the household
// tools (Shared, Relay) unless the turn has sharing on (the owner's turn
// in a household with members; never the system's). Registry.ExecuteTool
// refuses the same tools at execution, so a tool name the model invents
// is refused too.
func memberCatalog(ctx context.Context, session *sessions.Session, tools []Tool) []Tool {
	recorded := ""
	if session != nil {
		recorded = session.Context[sessions.ContextPrincipal]
	}
	p := principal.Effective(ctx, recorded)
	if !p.IsMember() {
		out := tools
		for i, t := range tools {
			if hiddenFromOwner(ctx, p, t.Name) {
				out = withoutHidden(ctx, p, tools, i)
				break
			}
		}
		return householdVariants(ctx, p, out, len(out) == len(tools))
	}
	out := make([]Tool, 0, len(tools))
	for _, t := range tools {
		if !principal.ToolAllowedIn(ctx, p, t.Name) {
			continue
		}
		if t.MemberDescription != "" {
			t.Description = t.MemberDescription
		}
		if t.MemberHomeDescription != "" && principal.HomeEnabled(ctx, p) {
			t.Description = t.MemberHomeDescription
		}
		if t.MemberParameters != nil {
			t.Parameters = t.MemberParameters
		}
		t.MemberDescription, t.MemberParameters, t.MemberHomeDescription = "", nil, ""
		out = append(out, t)
	}
	return append(out, MemberPluginsFor(ctx, p).Tools...)
}

// hiddenFromOwner reports whether the owner's or the system's catalog
// leaves tool name out: member-only tools always, household tools without
// the turn's sharing switch.
func hiddenFromOwner(ctx context.Context, p principal.Principal, name string) bool {
	// The same decision Registry.ExecuteTool applies (review L7).
	return !principal.ToolAllowedIn(ctx, p, name)
}

// withoutHidden copies tools without the hidden ones; first is the index
// of the first such tool. The common case (none) does not copy.
func withoutHidden(ctx context.Context, p principal.Principal, tools []Tool, first int) []Tool {
	out := make([]Tool, 0, len(tools)-1)
	out = append(out, tools[:first]...)
	for _, t := range tools[first+1:] {
		if !hiddenFromOwner(ctx, p, t.Name) {
			out = append(out, t)
		}
	}
	return out
}

// householdVariants gives the owner's catalog the household variant of a
// tool (HouseholdDescription, HouseholdParameters) once the household has
// members; otherwise the catalog is returned as it is. shared says tools
// is the caller's slice, which is then copied before any change.
func householdVariants(ctx context.Context, p principal.Principal, tools []Tool, shared bool) []Tool {
	if !p.IsOwner() || !principal.SharingEnabled(ctx, p) {
		return tools
	}
	out := tools
	for i, t := range tools {
		if t.HouseholdDescription == "" && t.HouseholdParameters == nil {
			continue
		}
		if shared {
			out = append([]Tool(nil), tools...)
			shared = false
		}
		if t.HouseholdDescription != "" {
			out[i].Description = t.HouseholdDescription
		}
		if t.HouseholdParameters != nil {
			out[i].Parameters = t.HouseholdParameters
		}
		out[i].HouseholdDescription, out[i].HouseholdParameters = "", nil
	}
	return out
}

package principal

import "context"

// Household sharing (multi-user design 6.1 and 6.3, phase 3). Shared (the
// household space) and Relay (a confirmed message to another person) are
// the only tools that carry one person's text to another. They exist for a
// turn only when the gateway turned sharing on for it (WithSharing):
//
//   - a member's turn: the member's own switch in the registry
//     (members.Limits.Sharing), set at turn admission;
//   - the owner's turn: whether the household has members at all, so an
//     install without members never shows the owner either tool;
//   - the system (cron, heartbeat, MCP, automation): never (ToolAllowed).
//
// A context without the switch (a side call, a path that lost it) has no
// sharing: fail closed. The switch is bound to the principal the context
// carried when it was set, so an owner's turn that happens to act on a
// member's session (where the member's limits apply) never lends the
// member the owner's switch, and the reverse.

// sharingTools are the household tools, by normalized name.
var sharingTools = map[string]bool{"shared": true, "relay": true}

// IsSharingTool reports whether name is a household tool (Shared, Relay),
// matched the way the registry matches names.
func IsSharingTool(name string) bool { return sharingTools[normalizeTool(name)] }

type sharingKey struct{}

type sharingSwitch struct {
	id string
	on bool
}

// WithSharing records whether the turn of the principal on ctx (set it
// first, With) may use the household tools.
func WithSharing(ctx context.Context, on bool) context.Context {
	p, _ := From(ctx)
	return context.WithValue(ctx, sharingKey{}, sharingSwitch{id: p.ID, on: on})
}

// SharingEnabled reports whether p may use the household tools in ctx:
// the switch is on and was set for p.
func SharingEnabled(ctx context.Context, p Principal) bool {
	if ctx == nil {
		return false
	}
	sw, _ := ctx.Value(sharingKey{}).(sharingSwitch)
	return sw.on && sw.id == p.ID && (p.IsOwner() || p.IsMember())
}

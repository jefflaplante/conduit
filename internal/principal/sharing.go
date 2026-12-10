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
// sharing: fail closed.

// sharingTools are the household tools, by normalized name.
var sharingTools = map[string]bool{"shared": true, "relay": true}

// IsSharingTool reports whether name is a household tool (Shared, Relay),
// matched the way the registry matches names.
func IsSharingTool(name string) bool { return sharingTools[normalizeTool(name)] }

type sharingKey struct{}

// WithSharing records whether the turn may use the household tools.
func WithSharing(ctx context.Context, on bool) context.Context {
	return context.WithValue(ctx, sharingKey{}, on)
}

// SharingEnabled reports whether ctx's turn may use the household tools.
func SharingEnabled(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	on, _ := ctx.Value(sharingKey{}).(bool)
	return on
}

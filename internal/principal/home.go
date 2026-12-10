package principal

import "context"

// Member home (multi-user design 6.4 and 7, phase 4). A member's home
// screen, the home devices the owner granted them, and the Home tool exist
// for a member's turn only when the gateway turned the member's home
// switch on for it (WithHome), from the member's registry entry
// (members.Limits.Home), at turn admission. With the switch off the
// member's catalog, prompt and frames are exactly those of phase 3.
//
// The switch does not concern the owner or the system: the owner's Home
// tool and home screen are unchanged, and a context without the switch
// (a side call, a path that lost it) has no member home: fail closed. Like
// the memory and sharing switches it is bound to the principal the context
// carried when it was set, so the owner's turn on a member's session never
// lends the member a switch.

// homeTools are the member tools that need the home switch, by normalized
// name. The Widget tool is not one: without the switch a member keeps it
// for the session dock, and its home-scope actions are refused in the
// tool (principal.HomeEnabled).
var homeTools = map[string]bool{"home": true}

// IsHomeTool reports whether name is a member tool that needs the home
// switch (Home), matched the way the registry matches names.
func IsHomeTool(name string) bool { return homeTools[normalizeTool(name)] }

type homeKey struct{}

// WithHome records whether the member on ctx (set it first, With) has
// their home turned on.
func WithHome(ctx context.Context, on bool) context.Context {
	p, _ := From(ctx)
	return context.WithValue(ctx, homeKey{}, sharingSwitch{id: p.ID, on: on})
}

// HomeEnabled reports whether member p has their home turned on in ctx:
// the switch is on and was set for p. Never true for the owner or the
// system, whose home is not a member home.
func HomeEnabled(ctx context.Context, p Principal) bool {
	if ctx == nil {
		return false
	}
	sw, _ := ctx.Value(homeKey{}).(sharingSwitch)
	return sw.on && sw.id == p.ID && p.IsMember()
}

package principal

import "context"

// A member's reminders exist for their turn only when the gateway said so
// at admission (WithReminders): never for a guest, nor for a member whose
// limit is none (members.Member.RemindersOn). Bound to the principal like
// the memory, sharing and home switches.

type remindersKey struct{}

// WithReminders records whether the member on ctx (set it first, With) may
// have reminders.
func WithReminders(ctx context.Context, on bool) context.Context {
	p, _ := From(ctx)
	return context.WithValue(ctx, remindersKey{}, sharingSwitch{id: p.ID, on: on})
}

// RemindersEnabled reports whether member p may have reminders in ctx.
func RemindersEnabled(ctx context.Context, p Principal) bool {
	if ctx == nil {
		return false
	}
	sw, _ := ctx.Value(remindersKey{}).(sharingSwitch)
	return sw.on && sw.id == p.ID && p.IsMember()
}

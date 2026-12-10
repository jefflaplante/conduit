package display

import (
	"context"
	"testing"

	"conduit/internal/approval"
	"conduit/internal/principal"
)

// Multi-user phase 0: the home screen needs the owner principal; a live
// turn or a scheduled source alone is not enough.
func TestHomeWritesNeedTheOwnerPrincipal(t *testing.T) {
	_, widget, hub := newTools(t)
	put := map[string]interface{}{
		"action": "put", "id": "weather", "slot": "home",
		"root": map[string]interface{}{"type": "divider"},
	}
	member, _ := principal.Member("m_rex")
	live := approval.WithInteractiveOrigin(sessionCtx(), approval.Origin{Source: "test"})
	for name, ctx := range map[string]context.Context{
		"live, no principal":   live,
		"live member":          principal.With(live, member),
		"live system":          principal.With(live, principal.System),
		"cron, no principal":   approval.WithNonInteractive(sessionCtx(), "cron"),
		"cron as a member":     principal.With(approval.WithNonInteractive(sessionCtx(), "cron"), member),
		"heartbeat, no owner":  approval.WithNonInteractive(sessionCtx(), "heartbeat"),
		"owner sub-agent turn": principal.With(approval.WithNonInteractive(sessionCtx(), "subagent"), principal.Owner),
	} {
		if res, _ := widget.Execute(ctx, put); res.Success {
			t.Errorf("%s changed the home screen", name)
		}
	}
	if snap, _ := hub.HomeSnapshot(); len(snap.Widgets) != 0 {
		t.Fatal("a refused write reached the home screen")
	}
	if !homeWriteAllowed(principal.With(live, principal.Owner)) {
		t.Fatal("the owner's live turn was refused")
	}
}

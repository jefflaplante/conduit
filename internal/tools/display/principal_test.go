package display

import (
	"context"
	"strings"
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

// Multi-user phase 1: a member's Widget calls see only their own
// conversation; the owner's home tiles, pages and tile ids stay hidden.
func TestMemberWidgetSeesNoHomeScreen(t *testing.T) {
	_, widget, _ := newTools(t)
	ownerLive := principal.With(approval.WithInteractiveOrigin(sessionCtx(), approval.Origin{Source: "test"}), principal.Owner)
	put := map[string]interface{}{
		"action": "put", "id": "owner-tile", "slot": "home",
		"root": map[string]interface{}{"type": "text", "value": "CANARY-OWNER-HOME"},
	}
	if res, _ := widget.Execute(ownerLive, put); !res.Success {
		t.Fatalf("owner put: %+v", res)
	}
	member, _ := principal.Member("m_rex")
	mctx := principal.With(approval.WithInteractiveOrigin(sessionCtx(), approval.Origin{Source: "test"}), member)

	res, _ := widget.Execute(mctx, map[string]interface{}{"action": "list"})
	if !res.Success || strings.Contains(res.Content, "CANARY") || strings.Contains(res.Content, "owner-tile") ||
		strings.Contains(res.Content, "home") {
		t.Fatalf("member list leaked the home screen: %+v", res)
	}
	for _, action := range []string{"pages", "place", "page_set", "page_remove"} {
		res, _ := widget.Execute(mctx, map[string]interface{}{"action": action, "id": "owner-tile", "page": "1", "name": "x"})
		if res.Success || strings.Contains(res.Content+res.Error, "Home") {
			t.Errorf("member %s: %+v", action, res)
		}
	}
	// Removing the owner's tile id from a member conversation does not
	// reach the home screen.
	res, _ = widget.Execute(mctx, map[string]interface{}{"action": "remove", "id": "owner-tile"})
	if strings.Contains(res.Content+res.Error, "home screen") {
		t.Fatalf("member remove probed the home screen: %+v", res)
	}
	// Owner listing unchanged.
	res, _ = widget.Execute(ownerLive, map[string]interface{}{"action": "list"})
	if !strings.Contains(res.Content, "CANARY-OWNER-HOME") {
		t.Fatalf("owner list lost the home screen: %+v", res)
	}
}

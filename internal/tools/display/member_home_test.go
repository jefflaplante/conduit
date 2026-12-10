package display

import (
	"context"
	"strings"
	"testing"

	"conduit/internal/approval"
	"conduit/internal/principal"
)

// Phase 4: sharing a home tile is the owner's, in a live turn only; the
// result warns about refreshes and devices; the owner's listing marks the
// tile; a member's home writes go to their own home only with home on.
func TestWidgetShare(t *testing.T) {
	_, widget, hub := newTools(t)
	live := approval.WithInteractiveOrigin(sessionCtx(), approval.Origin{Source: "test"})
	owner := principal.With(live, principal.Owner)
	put := map[string]interface{}{
		"action": "put", "id": "house", "slot": "home", "refresh_every": "1h", "refresh_instructions": "update",
		"root": map[string]interface{}{"type": "stack", "children": []interface{}{
			map[string]interface{}{"type": "entity", "entity": "light.hall"},
		}},
	}
	if res, _ := widget.Execute(owner, put); !res.Success {
		t.Fatalf("put: %+v", res)
	}
	share := map[string]interface{}{"action": "share", "id": "house", "shared": true}
	member, _ := principal.Member("m_rex")
	for name, ctx := range map[string]context.Context{
		"cron as owner":      principal.With(approval.WithNonInteractive(sessionCtx(), "cron"), principal.Owner),
		"heartbeat as owner": principal.With(approval.WithNonInteractive(sessionCtx(), "heartbeat"), principal.Owner),
		"live member":        principal.WithHome(principal.With(live, member), true),
		"live system":        principal.With(live, principal.System),
	} {
		if res, _ := widget.Execute(ctx, share); res.Success {
			t.Errorf("%s shared a tile", name)
		}
	}
	if len(hub.SharedHomeTiles()) != 0 {
		t.Fatal("a refused share took effect")
	}
	res, _ := widget.Execute(owner, share)
	if !res.Success || !strings.Contains(res.Content, "refresh schedule") || !strings.Contains(res.Content, "light.hall") {
		t.Fatalf("share: %+v", res)
	}
	res, _ = widget.Execute(owner, map[string]interface{}{"action": "list"})
	if !strings.Contains(res.Content, `"shared_with_members":true`) {
		t.Fatalf("owner list does not mark the shared tile: %s", res.Content)
	}
	if res, _ := widget.Execute(owner, map[string]interface{}{"action": "share", "id": "house"}); res.Success {
		t.Fatal("share without shared accepted")
	}
	if res, _ := widget.Execute(owner, map[string]interface{}{"action": "share", "id": "nope", "shared": true}); res.Success {
		t.Fatal("shared a missing tile")
	}
}

func TestMemberWidgetHome(t *testing.T) {
	_, widget, hub := newTools(t)
	member, _ := principal.Member("m_rex")
	live := principal.With(approval.WithInteractiveOrigin(sessionCtx(), approval.Origin{Source: "test"}), member)
	put := map[string]interface{}{"action": "put", "id": "todo", "slot": "home", "root": map[string]interface{}{"type": "divider"}}
	if res, _ := widget.Execute(live, put); res.Success {
		t.Fatal("home write with home off")
	}
	on := principal.WithHome(live, true)
	if res, _ := widget.Execute(on, put); !res.Success {
		t.Fatalf("member home put: %+v", res)
	}
	if _, ok := hub.MemberHomeWidget("m_rex", "todo"); !ok {
		t.Fatal("tile not on the member's home")
	}
	if _, ok := hub.HomeWidget("todo"); ok {
		t.Fatal("member tile on the owner's home")
	}
	for _, bad := range []map[string]interface{}{
		{"action": "put", "id": "r", "slot": "home", "refresh_every": "5m", "refresh_instructions": "x", "root": map[string]interface{}{"type": "divider"}},
		{"action": "put", "id": "p", "slot": "home", "page": "2", "root": map[string]interface{}{"type": "divider"}},
		{"action": "put", "id": "shared.x", "slot": "home", "root": map[string]interface{}{"type": "divider"}},
		{"action": "patch", "id": "todo", "slot": "home", "data": map[string]interface{}{"a": 1}},
	} {
		if res, _ := widget.Execute(on, bad); res.Success {
			t.Errorf("accepted %v", bad)
		}
	}
	res, _ := widget.Execute(on, map[string]interface{}{"action": "list"})
	if !strings.Contains(res.Content, `"home":[`) || !strings.Contains(res.Content, "todo") {
		t.Fatalf("member list = %s", res.Content)
	}
	if res, _ := widget.Execute(on, map[string]interface{}{"action": "remove", "id": "todo"}); !res.Success {
		t.Fatalf("remove own tile (no slot): %+v", res)
	}
	if _, ok := hub.MemberHomeWidget("m_rex", "todo"); ok {
		t.Fatal("remove did not reach the member's home")
	}
	if desc := widget.(interface{ MemberHomeDescription() string }).MemberHomeDescription(); !strings.Contains(desc, "own home screen") || strings.Contains(desc, "owner's devices") {
		t.Fatalf("member home description = %q", desc)
	}
}

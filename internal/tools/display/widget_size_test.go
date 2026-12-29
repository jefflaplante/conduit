package display

import (
	"strings"
	"testing"

	"conduit/internal/approval"
	"conduit/internal/principal"
)

// put takes a home tile's size limits, cleans a bad one with a warning,
// keeps them on a put without them, and list shows them.
func TestWidgetPutSize(t *testing.T) {
	_, widget, hub := newTools(t)
	ctx := ownerCtx()
	root := map[string]interface{}{"type": "divider"}
	ok, out := execTool(t, widget, ctx, map[string]interface{}{"action": "put", "slot": "home", "id": "news", "root": root,
		"width": "fixed", "max_height": float64(60), "compact": "hide"})
	if !ok || !strings.Contains(out, "WARNING: max_height 60 was raised to 120") {
		t.Fatalf("put = %v %s", ok, out)
	}
	if ok, out := execTool(t, widget, ctx, map[string]interface{}{"action": "put", "slot": "home", "id": "news", "root": root}); !ok {
		t.Fatalf("plain put: %s", out)
	}
	w, _ := hub.HomeWidget("news")
	if w.Width != "fixed" || w.MaxHeight != 120 || w.Compact != "hide" {
		t.Fatalf("stored = %+v", w)
	}
	ok, out = execTool(t, widget, ctx, map[string]interface{}{"action": "list"})
	if !ok || !strings.Contains(out, `"width":"fixed"`) || !strings.Contains(out, `"max_height":120`) || !strings.Contains(out, `"compact":"hide"`) {
		t.Fatalf("list = %s", out)
	}
	if ok, _ := execTool(t, widget, ctx, map[string]interface{}{"action": "put", "id": "dock", "root": root, "width": "fixed"}); ok {
		t.Fatal("size accepted on a conversation widget")
	}
	member, _ := principal.Member("m_rex")
	live := principal.WithHome(principal.With(approval.WithInteractiveOrigin(sessionCtx(), approval.Origin{Source: "test"}), member), true)
	if ok, _ := execTool(t, widget, live, map[string]interface{}{"action": "put", "slot": "home", "id": "mine", "root": root, "max_width": float64(300)}); !ok {
		t.Fatal("size refused on a member's home tile")
	}
	if w, _ := hub.MemberHomeWidget("m_rex", "mine"); w == nil || w.MaxWidth != 300 {
		t.Fatalf("member's tile = %+v", w)
	}
}

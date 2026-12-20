package display

import (
	"context"
	"strings"
	"testing"

	"conduit/internal/approval"
	"conduit/internal/principal"
)

// cronCtx is the owner's scheduled turn: it may change the home screen,
// not its layouts.
func cronCtx() context.Context {
	return principal.With(approval.WithNonInteractive(sessionCtx(), "cron"), principal.Owner)
}

// page_layout sets a page's layout in the owner's live turn, refuses a
// bad one with the reason, clears it with the grid, and pages shows it.
func TestWidgetPageLayout(t *testing.T) {
	_, widget, hub := newTools(t)
	ctx := ownerCtx()
	ok, out := execTool(t, widget, ctx, map[string]interface{}{"action": "page_layout", "page": "1",
		"layout": map[string]interface{}{"kind": "columns", "widths": []interface{}{0.5, 0.25, 0.25}}})
	if !ok || !strings.Contains(out, "columns (0.50, 0.25, 0.25)") {
		t.Fatalf("page_layout = %v %s", ok, out)
	}
	if pages, _ := hub.HomePages(); pages[0].Layout == nil || len(pages[0].Layout.Widths) != 3 {
		t.Fatalf("pages = %+v", pages)
	}
	ok, out = execTool(t, widget, ctx, map[string]interface{}{"action": "pages"})
	if !ok || !strings.Contains(out, `"layout":{"kind":"columns","widths":[0.5,0.25,0.25]}`) {
		t.Fatalf("pages = %s", out)
	}
	if ok, out := execTool(t, widget, ctx, map[string]interface{}{"action": "page_layout", "page": "1",
		"layout": map[string]interface{}{"kind": "columns", "widths": []interface{}{0.9}}}); ok || !strings.Contains(out, "2 to 4") {
		t.Fatalf("bad layout = %v %s", ok, out)
	}
	if ok, out := execTool(t, widget, ctx, map[string]interface{}{"action": "page_layout", "page": "Nope"}); ok || !strings.Contains(out, "pages are") {
		t.Fatalf("unknown page = %v %s", ok, out)
	}
	if ok, _ := execTool(t, widget, cronCtx(), map[string]interface{}{"action": "page_layout", "page": "1"}); ok {
		t.Fatal("a scheduled turn changed a layout")
	}
	if ok, out := execTool(t, widget, ctx, map[string]interface{}{"action": "page_layout", "page": "1", "layout": map[string]interface{}{"kind": "grid"}}); !ok || !strings.Contains(out, "grid") {
		t.Fatalf("grid = %v %s", ok, out)
	}
	if pages, _ := hub.HomePages(); pages[0].Layout != nil {
		t.Fatalf("not cleared: %+v", pages[0].Layout)
	}
}

package display

import (
	"strings"
	"testing"

	"conduit/internal/approval"
	"conduit/internal/principal"
	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

// Multi-user phase 2 (phase 1 review carry-over): node types the owner's
// clients declared are never described to a member, in the tool
// description or through describe, and a member's scene cannot use them.
func TestMemberCanvasHidesOwnerClientNodes(t *testing.T) {
	accepted, _, _ := surface.DeclareClientNodes("canary-owner-mac", []surface.ClientNode{{
		Type: "canaryowner", Summary: "CANARY-OWNER-NODE summary",
		Props: []surface.ClientProp{{Name: "label", Kind: "string"}},
	}})
	if len(accepted) != 1 {
		t.Fatalf("accepted %v", accepted)
	}
	t.Cleanup(func() { surface.DeclareClientNodes("canary-owner-mac", nil) })

	canvas, widget, _ := newTools(t)
	if !strings.Contains(canvas.Description(), "canaryowner") {
		t.Fatal("owner description lost the client node")
	}
	for _, tl := range []types.Tool{canvas, widget} {
		mtd, ok := tl.(types.MemberToolDefinition)
		if !ok {
			t.Fatalf("%s has no member definition", tl.Name())
		}
		if d := mtd.MemberDescription(); strings.Contains(strings.ToLower(d), "canary") || strings.Contains(d, "workspace") {
			t.Fatalf("%s member description leaks: %s", tl.Name(), d)
		}
	}
	member, _ := principal.Member("m_ana")
	mctx := principal.With(approval.WithInteractiveOrigin(sessionCtx(), approval.Origin{Source: "test"}), member)
	for _, tl := range []types.Tool{canvas, widget} {
		for _, args := range []map[string]interface{}{
			{"action": "describe", "nodes": []interface{}{"canaryowner"}},
			{"action": "describe"},
		} {
			res, _ := tl.Execute(mctx, args)
			if res == nil || strings.Contains(strings.ToLower(res.Content), "canary-owner") ||
				strings.Contains(res.Content, "CANARY") || strings.Contains(res.Content, "- canaryowner") {
				t.Fatalf("%s describe leaked to a member: %+v", tl.Name(), res)
			}
		}
	}
	res, _ := canvas.Execute(mctx, map[string]interface{}{"action": "set",
		"root": map[string]interface{}{"type": "stack", "children": []interface{}{map[string]interface{}{"type": "canaryowner", "label": "x"}}}})
	if res == nil || res.Success {
		t.Fatalf("member scene with an owner client node accepted: %+v", res)
	}
	res, _ = widget.Execute(mctx, map[string]interface{}{"action": "put", "id": "w",
		"root": map[string]interface{}{"type": "canaryowner", "label": "x"}})
	if res == nil || res.Success {
		t.Fatalf("member widget with an owner client node accepted: %+v", res)
	}
	// The owner still describes and draws it.
	octx := principal.With(approval.WithInteractiveOrigin(sessionCtx(), approval.Origin{Source: "test"}), principal.Owner)
	if res, _ := canvas.Execute(octx, map[string]interface{}{"action": "describe", "nodes": []interface{}{"canaryowner"}}); !strings.Contains(res.Content, "CANARY-OWNER-NODE") {
		t.Fatalf("owner describe = %+v", res)
	}
	if res, _ := canvas.Execute(octx, map[string]interface{}{"action": "set", "root": map[string]interface{}{"type": "canaryowner", "label": "x"}}); !res.Success {
		t.Fatalf("owner scene refused: %+v", res)
	}
}

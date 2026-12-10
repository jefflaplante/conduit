package surface

import (
	"regexp"
	"strings"
	"testing"
)

// Multi-user phase 2 (carry-over from the phase 1 review): a member's tool
// description and describe answers never name the node types the owner's
// clients declared, and a member's scene that uses one is detected.
func TestBuiltinVocabularyHidesClientNodes(t *testing.T) {
	resetClientNodes(t)
	if _, rejected, _ := DeclareClientNodes("owner-mac", []ClientNode{ratingNode()}); len(rejected) != 0 {
		t.Fatalf("rejected %v", rejected)
	}
	if !strings.Contains(SchemaIndex(), "rating") || !strings.Contains(Describe([]string{"rating"}, ""), "owner-mac") {
		t.Fatal("owner vocabulary lost the client node")
	}
	for name, text := range map[string]string{
		"index":         SchemaIndexBuiltin(),
		"describe":      DescribeBuiltin([]string{"rating", "text"}, ""),
		"describe all":  DescribeBuiltin(nil, ""),
		"describe miss": DescribeBuiltin([]string{"nope"}, ""),
	} {
		if ratingWord.MatchString(text) && name != "describe" {
			t.Errorf("%s names the client node:\n%s", name, text)
		}
		if strings.Contains(text, "owner-mac") || strings.Contains(text, "stars") {
			t.Errorf("%s leaks the client declaration:\n%s", name, text)
		}
	}
	// Asked for by name, it is reported as unknown, with only built-ins offered.
	d := DescribeBuiltin([]string{"rating"}, "")
	if !strings.Contains(d, "Not node types: rating.") || strings.Count(d, "rating") != 1 {
		t.Fatalf("describe rating = %s", d)
	}
	if !IsClientNode("rating") || IsClientNode("text") || IsClientNode("nope") {
		t.Fatal("IsClientNode")
	}
	scene := Node{"type": "stack", "children": []interface{}{
		map[string]interface{}{"type": "text", "value": "x"},
		map[string]interface{}{"type": "panel", "children": []interface{}{map[string]interface{}{"type": "rating"}}},
	}}
	if typ, ok := FirstClientNode(scene); !ok || typ != "rating" {
		t.Fatalf("FirstClientNode = %q %v", typ, ok)
	}
	if _, ok := FirstClientNode(Node{"type": "text", "value": "rating"}); ok {
		t.Fatal("a value equal to a client type is not a node")
	}
	for _, n := range BuiltinNodeTypes() {
		if n == "rating" {
			t.Fatal("BuiltinNodeTypes lists a client node")
		}
	}
}

var ratingWord = regexp.MustCompile(`\brating\b`)

// Review H1: with BuiltinOnly the validator's errors never name a
// client-declared type and a client type is refused.
func TestValidateBuiltinOnlyHidesClientNodes(t *testing.T) {
	resetClientNodes(t)
	if _, rejected, _ := DeclareClientNodes("owner-mac", []ClientNode{{Type: "secretownerwidget", Summary: "s",
		Props: []ClientProp{{Name: "label", Kind: "string"}}}}); len(rejected) != 0 {
		t.Fatalf("rejected %v", rejected)
	}
	lim := DefaultLimits()
	if _, err := Validate(Node{"type": "zzz"}, lim); err == nil || !strings.Contains(err.Error(), "secretownerwidget") {
		t.Fatalf("owner validation lost the client type: %v", err)
	}
	lim.BuiltinOnly = true
	for _, n := range []Node{{"type": "zzz"}, {"value": "x"}, {"type": ""},
		{"type": "stack", "children": []interface{}{map[string]interface{}{"type": "nope"}}}} {
		_, err := Validate(n, lim)
		if err == nil || strings.Contains(err.Error(), "secretownerwidget") {
			t.Fatalf("builtin-only validation of %v: %v", n, err)
		}
	}
	if _, err := Validate(Node{"type": "secretownerwidget", "label": "x"}, lim); err == nil {
		t.Fatal("a client type passed builtin-only validation")
	}
	// Store.Apply honours Op.BuiltinOnly on set, put and patch.
	st := NewStore(DefaultLimits(), 0)
	for _, op := range []*Op{
		{Op: OpCanvasSet, BuiltinOnly: true, Canvas: &Canvas{Root: Node{"type": "zzz"}}},
		{Op: OpWidgetPut, BuiltinOnly: true, Widget: &Widget{ID: "w", Root: Node{"value": "x"}}},
	} {
		if _, err := st.Apply("s", op); err == nil || strings.Contains(err.Error(), "secretownerwidget") {
			t.Fatalf("apply %s: %v", op.Op, err)
		}
	}
	if _, err := st.Apply("s", &Op{Op: OpCanvasSet, BuiltinOnly: true, Canvas: &Canvas{Root: Node{"type": "text", "id": "a", "value": "x"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Apply("s", &Op{Op: OpCanvasPatch, BuiltinOnly: true, NodeID: "a", Node: Node{"type": "zzz"}}); err == nil || strings.Contains(err.Error(), "secretownerwidget") {
		t.Fatalf("patch: %v", err)
	}
}

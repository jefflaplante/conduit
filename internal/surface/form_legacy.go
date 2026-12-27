package surface

// The form additions (action_form.go: a text field's `multiline` and
// `content`, a form's `submit`) for a client that did not declare
// surface.forms.v1: they are left out, and the field is a line of text. The
// gateway checks what comes back against the stored field, which takes a
// line too. The stored scene is never changed.

// LegacyFormsOp returns op as a client without surface.forms.v1 is sent it.
// It is op itself when nothing in it needs changing.
func LegacyFormsOp(op *Op) *Op {
	return rewriteOp(op, needsFormsLegacy, func(n Node) {
		for _, form := range nodeForms(n) {
			delete(form, "submit")
			for _, f := range asObjects(form["fields"]) {
				delete(f, "multiline")
				delete(f, "content")
			}
		}
	})
}

func needsFormsLegacy(n Node) bool {
	for _, form := range nodeForms(n) {
		if _, has := form["submit"]; has {
			return true
		}
		for _, f := range asObjects(form["fields"]) {
			_, long := f["multiline"]
			_, content := f["content"]
			if long || content {
				return true
			}
		}
	}
	return false
}

// nodeForms is every form a node carries itself: a button's, those of a
// list's row actions, those of the buttons under a board.
func nodeForms(n Node) []map[string]interface{} {
	var out []map[string]interface{}
	add := func(holder map[string]interface{}) {
		if form, ok := holder["form"].(map[string]interface{}); ok {
			out = append(out, form)
		}
	}
	switch t, _ := n["type"].(string); t {
	case "action":
		add(n)
	case "list":
		for _, a := range asObjects(n["actions"]) {
			add(a)
		}
	case "flapboard":
		compose, _ := n["compose"].(map[string]interface{})
		for _, a := range asObjects(compose["actions"]) {
			add(a)
		}
	}
	return out
}

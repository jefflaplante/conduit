package surface

import (
	"strings"
	"testing"
)

func mailForm() Node {
	return Node{"type": "action", "action_id": "new", "label": "New", "form": map[string]interface{}{
		"title": "New message", "submit": "Send", "fields": []interface{}{
			map[string]interface{}{"name": "to", "label": "To", "kind": "text", "content": "email"},
			map[string]interface{}{"name": "text", "label": "Message", "kind": "text", "multiline": true},
		}}, "plugin": map[string]interface{}{"tool": "send", "args": map[string]interface{}{"to": "{{form.to}}", "text": "{{form.text}}"}}}
}

func TestFormLongText(t *testing.T) {
	if err := validateForm(mailForm()["form"], "form"); err != nil {
		t.Fatal(err)
	}
	fields := ActionForm(mailForm(), "new")
	got, ok := CleanForm(fields, map[string]string{"to": "a@example.com\nb", "text": " Hi,\r\n\r\n\tone\u202e\u0007\rtwo {{form.to}} \n"})
	if !ok || got["to"] != "a@example.com b" || got["text"] != "Hi,\n\n\tone\ntwo {{form.to}}" {
		t.Fatalf("%q %v", got, ok)
	}
	for text, want := range map[string]bool{
		strings.Repeat("é", FormMaxLongText):   true,
		strings.Repeat("é", FormMaxLongText+1): false,
		" \n\n":                                false,
		"\u200b":                               false,
	} {
		if _, ok := CleanForm(fields, map[string]string{"to": "a", "text": text}); ok != want {
			t.Errorf("%d characters: %v", len([]rune(text)), ok)
		}
	}
}

func TestFormLongTextRefused(t *testing.T) {
	for name, field := range map[string]map[string]interface{}{
		"multiline time":  {"name": "a", "label": "A", "kind": "time", "multiline": true},
		"multiline word":  {"name": "a", "label": "A", "kind": "text", "multiline": "yes"},
		"content time":    {"name": "a", "label": "A", "kind": "time", "content": "email"},
		"unknown content": {"name": "a", "label": "A", "kind": "text", "content": "phone"},
	} {
		if err := validateForm(map[string]interface{}{"fields": []interface{}{field}}, "form"); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	ok := []interface{}{map[string]interface{}{"name": "a", "label": "A", "kind": "text"}}
	for _, submit := range []interface{}{"", 1.0, strings.Repeat("x", FormMaxSubmit+1)} {
		if err := validateForm(map[string]interface{}{"fields": ok, "submit": submit}, "form"); err == nil {
			t.Errorf("submit %v was accepted", submit)
		}
	}
}

// An older client is sent lines of text, wherever a form can be, and the
// stored scene stays as it was.
func TestLegacyForms(t *testing.T) {
	form := func() map[string]interface{} { return mailForm()["form"].(map[string]interface{}) }
	root := Node{"type": "stack", "children": []interface{}{
		map[string]interface{}(mailForm()),
		map[string]interface{}{"type": "list", "actions": []interface{}{map[string]interface{}{"id": "a", "form": form()}}},
		map[string]interface{}{"type": "flapboard", "compose": map[string]interface{}{"actions": []interface{}{map[string]interface{}{"id": "a", "form": form()}}}},
	}}
	op := &Op{Op: OpWidgetPut, Widget: &Widget{ID: "v", Root: root}}
	old := string(mustJSON(t, LegacyFormsOp(op)))
	for _, word := range []string{"multiline", `"content"`, "submit"} {
		if strings.Contains(old, word) {
			t.Errorf("%s is in %s", word, old)
		}
	}
	if strings.Count(old, `"kind":"text"`) != 6 || strings.Count(string(mustJSON(t, op)), "multiline") != 3 {
		t.Errorf("legacy %s", old)
	}
	plain := &Op{Op: OpWidgetPut, Widget: &Widget{ID: "v", Root: Node{"type": "text", "text": "x"}}}
	if LegacyFormsOp(plain) != plain {
		t.Error("an op without forms was copied")
	}
}

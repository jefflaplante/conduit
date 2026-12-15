package surface

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

const composeBoard = `{"type":"stack","children":[
 {"type":"flapboard","id":"draft","rows":1,"cols":5,"cells":[[8,5,12,12,15]],
  "compose":{"placeholder":"Write a message","text":"HELLO","align":"center","rev":3,"actions":[
   {"id":"send","label":"Send","style":"primary","plugin":{"tool":"send","args":{"text":"{{input.text}}","align":"{{input.align}}","op":"{{op_id}}"}}},
   {"id":"later","label":"Schedule","form":{"title":"Schedule","fields":[
      {"name":"at","label":"Time","kind":"time","default":"07:00"},
      {"name":"repeat","label":"Repeat","kind":"choice","default":"daily","options":[{"value":"once","label":"Once"},{"value":"daily","label":"Every day"}]}]},
    "plugin":{"tool":"schedule_add","args":{"text":"{{input.text}}","at":"{{form.at}}","repeat":"{{form.repeat}}"}}},
   {"id":"discard","label":"Discard","confirm":"Discard the draft?","plugin":{"tool":"draft_set","args":{"text":""}}}]}},
 {"type":"action","action_id":"quiet","label":"Quiet hours","form":{"fields":[
    {"name":"from","label":"From","kind":"time"},{"name":"note","label":"Note","kind":"text","optional":true,"placeholder":"Why"}]},
  "plugin":{"tool":"settings_set","args":{"quiet_from":"{{form.from}}","note":"{{form.note}}","fixed":7}}},
 {"type":"list","id":"queue","actions":[{"id":"move","label":"Move","form":{"fields":[{"name":"at","label":"Time","kind":"time"}]},
    "plugin":{"tool":"schedule_move","args":{"id":"{{item.ref}}","at":"{{form.at}}"}}}],
  "items":[{"id":"q1","ref":"ab12cd34","title":"GOOD MORNING"}]}]}`

func TestFlapComposeValidation(t *testing.T) {
	root := mustNode(t, composeBoard)
	if _, err := Validate(root, DefaultLimits()); err != nil {
		t.Fatalf("a board with compose and forms: %v", err)
	}
	if err := checkListPlugins(root, "vesta"); err != nil {
		t.Fatalf("in a plugin's tile: %v", err)
	}
	if err := checkListPlugins(root, ""); err == nil {
		t.Fatal("a compose field was accepted outside a plugin's tile")
	}
	tools := fmt.Sprint(ListPluginTools(root))
	for _, want := range []string{"send", "schedule_add", "draft_set", "settings_set", "schedule_move"} {
		if !strings.Contains(tools, want) {
			t.Errorf("tools %q lack %s", tools, want)
		}
	}
	for name, c := range map[string]struct{ old, new, want string }{
		"no board id":          {`"id":"draft",`, ``, "is required on a flapboard with `compose`"},
		"an odd align":         {`"align":"center"`, `"align":"right"`, "left, center"},
		"a fractional rev":     {`"rev":3`, `"rev":3.5`, "whole number"},
		"no actions":           {`"rev":3,"actions":[`, `"rev":3,"actionz":[`, "unknown field"},
		"an odd style":         {`"style":"primary"`, `"style":"loud"`, "primary or plain"},
		"a row template":       {`"op":"{{op_id}}"`, `"op":"{{item.id}}"`, "no rows"},
		"an undeclared field":  {`"at":"{{form.at}}","repeat"`, `"at":"{{form.when}}","repeat"`, "{{form.when}}"},
		"an unused field":      {`"repeat":"{{form.repeat}}"}}`, `"repeat":"daily"}}`, `field "repeat" is not used`},
		"a bad default time":   {`"default":"07:00"`, `"default":"7am"`, "not a value this field takes"},
		"a default not chosen": {`"default":"daily"`, `"default":"hourly"`, "not a value this field takes"},
		"a choice no options":  {`,"options":[{"value":"once","label":"Once"},{"value":"daily","label":"Every day"}]`, ``, "a choice needs"},
		"options on a time":    {`"kind":"time","default":"07:00"`, `"kind":"time","options":[{"value":"a","label":"A"}]`, "only for kind"},
		"an odd kind":          {`"kind":"time","default":"07:00"`, `"kind":"date"`, "time, choice, text"},
		"a duplicate field":    {`{"name":"from","label":"From","kind":"time"},{"name":"note"`, `{"name":"note","label":"From","kind":"time"},{"name":"note"`, "duplicate field"},
		"optional on a time":   {`{"name":"from","label":"From","kind":"time"}`, `{"name":"from","label":"From","kind":"time","optional":true}`, "only for kind"},
		"a button template":    {`"fixed":7`, `"fixed":"{{op_id}}"`, "a button's arguments are fixed"},
		"align in a list":      {`"id":"{{item.ref}}","at"`, `"id":"{{input.align}}","at"`, "only for a flapboard"},
		"a form with no call":  {`"plugin":{"tool":"settings_set","args":{"quiet_from":"{{form.from}}","note":"{{form.note}}","fixed":7}}`, `"mqtt":{"topic":"acme/x","payload":"1"}`, "only for an action that calls a plugin"},
	} {
		if !strings.Contains(composeBoard, c.old) {
			t.Fatalf("%s: the test replaces text the scene does not have", name)
		}
		_, err := Validate(mustNode(t, strings.Replace(composeBoard, c.old, c.new, 1)), DefaultLimits())
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
	// Seven fields, five actions.
	field := `{"name":"f%","label":"F","kind":"text"},`
	var fields, args string
	for _, n := range "abcdefg" {
		fields += strings.ReplaceAll(field, "%", string(n))
		args += `"` + string(n) + `":"{{form.f` + string(n) + `}}",`
	}
	many := `{"type":"action","action_id":"a","label":"A","form":{"fields":[` + strings.TrimSuffix(fields, ",") + `]},"plugin":{"tool":"t","args":{` + strings.TrimSuffix(args, ",") + `}}}`
	if _, err := Validate(mustNode(t, many), DefaultLimits()); err == nil || !strings.Contains(err.Error(), "1 to 6 fields") {
		t.Errorf("seven fields: %v", err)
	}
}

func TestCleanBoardInput(t *testing.T) {
	for in, want := range map[string]string{
		"dinner at 7":            "dinner at 7",
		" one \r\ntwo\n\nfour\n": `one\ntwo\n\nfour`,
		"a\tb\a":                 "a b",
		"\nsecond row":           `\nsecond row`,
		"{{form.at}} {red}":      "{{form.at}} {red}",
	} {
		if got, ok := CleanBoardInput(in); !ok || got != want {
			t.Errorf("CleanBoardInput(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{"", " \n\t\n ", strings.Repeat("x\n", ListMaxInput)} {
		if got, ok := CleanBoardInput(in); ok {
			t.Errorf("CleanBoardInput accepted %q", clipTemplateName(got))
		}
	}
}

func TestFlapActionExpands(t *testing.T) {
	root := mustNode(t, composeBoard)
	a, code := HomeFlapAction(root, "draft", "later")
	if code != "" || !a.UsesText || len(a.Form) != 2 {
		t.Fatalf("later = %+v, %q", a, code)
	}
	form, ok := CleanForm(a.Form, map[string]string{"at": "18:30", "repeat": "once"})
	if !ok {
		t.Fatal("good values refused")
	}
	// One pass: text that looks like a template stays text.
	args := ExpandFlapAction(a, `{{form.at}}\n{{op_id}}`, "left", "op-1", form)
	if args["text"] != `{{form.at}}\n{{op_id}}` || args["at"] != "18:30" || args["repeat"] != "once" {
		t.Fatalf("args = %v", args)
	}
	for name, v := range map[string]map[string]string{
		"a missing field": {"at": "18:30"},
		"an odd time":     {"at": "24:00", "repeat": "once"},
		"not an option":   {"at": "18:30", "repeat": "hourly"},
		"an extra field":  {"at": "18:30", "repeat": "once", "more": "x"},
	} {
		if _, ok := CleanForm(a.Form, v); ok {
			t.Errorf("%s: accepted", name)
		}
	}
	send, _ := HomeFlapAction(root, "draft", "send")
	if got := ExpandFlapAction(send, "HI", "center", "op-2", nil); got["text"] != "HI" || got["align"] != "center" || got["op"] != "op-2" {
		t.Fatalf("send args = %v", got)
	}
	if d, _ := HomeFlapAction(root, "draft", "discard"); d.UsesText {
		t.Error("discard takes no text")
	}
	if _, code := HomeFlapAction(root, "draft", "nope"); code != ItemCodeUnknownAction {
		t.Errorf("unknown action: %q", code)
	}
	if _, code := HomeFlapAction(root, "other", "send"); code != ItemCodeUnknownItem {
		t.Errorf("unknown board: %q", code)
	}
	// A button's form: optional text may be empty, and is then "".
	fields := ActionForm(root, "quiet")
	vals, ok := CleanForm(fields, map[string]string{"from": "22:00"})
	if !ok || vals["note"] != "" {
		t.Fatalf("quiet form = %v, %v", vals, ok)
	}
	call, _ := ActionPlugin(root, "quiet")
	if got := ExpandActionPlugin(*call, vals); got["quiet_from"] != "22:00" || got["note"] != "" || got["fixed"] != float64(7) {
		t.Fatalf("quiet args = %v", got)
	}
	// A row action's form.
	decl, code := ListAction(root, "queue", "q1", "move", nil)
	if code != "" || len(decl.Form) != 1 {
		t.Fatalf("move = %+v %q", decl, code)
	}
	got, err := ExpandListPlugin(*decl.Plugin, "q1", decl.Ref, "op", "", map[string]string{"at": "06:15"})
	if err != nil || got["id"] != "ab12cd34" || got["at"] != "06:15" {
		t.Fatalf("move args = %v, %v", got, err)
	}
}

// A client that does not draw boards is offered no compose field and no
// action that asks for a form.
func TestFlapComposeLegacy(t *testing.T) {
	op := LegacyFlapOp(&Op{Op: "widget.put", Widget: &Widget{ID: "plugin.vesta.compose", Root: mustNode(t, composeBoard)}})
	raw, _ := json.Marshal(op.Widget.Root)
	s := string(raw)
	for _, gone := range []string{"compose", "form", "quiet", `"move"`, "flapboard"} {
		if strings.Contains(s, gone) {
			t.Errorf("the legacy form still has %s: %s", gone, s)
		}
	}
	if !strings.Contains(s, "HELLO") || !strings.Contains(s, "GOOD MORNING") {
		t.Errorf("the legacy form lost the board or the rows: %s", s)
	}
	if _, err := Validate(op.Widget.Root, DefaultLimits()); err != nil {
		t.Errorf("the legacy form is not a valid scene: %v", err)
	}
}

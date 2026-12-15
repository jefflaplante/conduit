package surface

import (
	"strings"
	"testing"
)

func TestCleanListInput(t *testing.T) {
	for in, want := range map[string]string{
		"  Call Rex  ":        "Call Rex",
		"a\tb\nc":             "a b c",
		"bell\a and \x00 nul": "bell and  nul",
		"rtl \u202e override": "rtl  override",
		"family 👨‍👩 stays":    "family 👨‍👩 stays",
		"{{item.ref}}":        "{{item.ref}}",
	} {
		got, ok := CleanListInput(in)
		if !ok || got != want {
			t.Errorf("CleanListInput(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "  \t ", "\a\x00", strings.Repeat("é", ListMaxInput+1)} {
		if got, ok := CleanListInput(in); ok {
			t.Errorf("CleanListInput(%q...) accepted as %q", clipTemplateName(in), got)
		}
	}
	if _, ok := CleanListInput(strings.Repeat("é", ListMaxInput)); !ok {
		t.Error("a line of exactly the limit was refused")
	}
}

const composeList = `{"type":"list","id":"today",
 "compose":{"placeholder":"Log a task","icon":"bujo-note","plugin":{"tool":"log","args":{"text":"{{input.text}}","scope":"day"}}},
 "actions":[{"id":"rewrite","label":"Rewrite","input":{"placeholder":"Again"},
             "plugin":{"tool":"migrate","args":{"id":"{{item.ref}}","rewrite":"{{input.text}}"}}}],
 "items":[{"id":"e1","ref":"7d1f","title":"Renew the Acme certificate"}]}`

func TestListInputValidation(t *testing.T) {
	root := mustNode(t, composeList)
	if _, err := Validate(root, DefaultLimits()); err != nil {
		t.Fatalf("a list with a compose line and an input action: %v", err)
	}
	if err := checkListPlugins(root, "bujo"); err != nil {
		t.Fatalf("in a plugin's tile: %v", err)
	}
	if err := checkListPlugins(root, ""); err == nil {
		t.Fatal("a compose line was accepted outside a plugin's tile")
	}
	for name, c := range map[string]struct{ old, new, want string }{
		"compose without the text":   {`"text":"{{input.text}}"`, `"text":"fixed"`, "{{input.text}}"},
		"compose naming a row":       {`"scope":"day"`, `"scope":"{{item.id}}"`, "no row"},
		"compose without a plugin":   {`,"plugin":{"tool":"log","args":{"text":"{{input.text}}","scope":"day"}}`, ``, "is required"},
		"compose with an odd icon":   {`"icon":"bujo-note"`, `"icon":"sparkle-pony"`, "list icons"},
		"compose with more":          {`"placeholder":"Log a task"`, `"placeholder":"Log a task","mqtt":{}`, "unknown field"},
		"a long placeholder":         {`"Log a task"`, `"` + strings.Repeat("x", ListMaxPlaceholder+1) + `"`, "placeholder"},
		"input without the text":     {`"rewrite":"{{input.text}}"`, `"rewrite":"x"`, "only for an action"},
		"the text without input":     {`"input":{"placeholder":"Again"},`, ``, "give the action an `input`"},
		"input with more":            {`{"placeholder":"Again"}`, `{"placeholder":"Again","secret":true}`, "unknown field"},
		"a compose list with no id":  {`"id":"today",`, ``, "is required"},
		"an unknown template":        {`{{input.text}}","scope"`, `{{input.html}}","scope"`, "only {{item.id}}"},
		"the text in an mqtt action": {`"plugin":{"tool":"migrate","args":{"id":"{{item.ref}}","rewrite":"{{input.text}}"}}`, `"mqtt":{"topic":"a/b","payload":"{{input.text}}"}`, "only {{item.id}}"},
	} {
		raw := strings.Replace(composeList, c.old, c.new, 1)
		if raw == composeList {
			t.Fatalf("%s: the fixture has no %q", name, c.old)
		}
		_, err := Validate(mustNode(t, raw), DefaultLimits())
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want one naming %q", name, err, c.want)
		}
	}
}

func TestComposeAndInputExpand(t *testing.T) {
	root := mustNode(t, composeList)
	c, ok := HomeCompose(root, "today")
	if !ok || c.Plugin.Tool != "log" {
		t.Fatalf("compose = %+v, %v", c, ok)
	}
	if _, ok := HomeCompose(root, "other"); ok {
		t.Fatal("a list that is not there has a compose line")
	}
	args := ExpandCompose(c.Plugin, "o Standup {{op_id}}", "op-1")
	if args["text"] != "o Standup {{op_id}}" || args["scope"] != "day" {
		t.Fatalf("compose args = %v", args)
	}
	d, code := ListAction(root, "today", "e1", "rewrite", nil)
	if code != "" || !d.Input {
		t.Fatalf("rewrite: code %q, input %v", code, d.Input)
	}
	got, err := ExpandListPlugin(*d.Plugin, "e1", d.Ref, "op-1", "Renew {{item.ref}} now", nil)
	if err != nil || got["id"] != "7d1f" || got["rewrite"] != "Renew {{item.ref}} now" {
		t.Fatalf("rewrite args = %v, %v", got, err)
	}
}

const buttonScene = `{"type":"stack","children":[
 {"type":"action","action_id":"day-close","label":"Close the day","confirm":"Sure?",
  "plugin":{"tool":"review_close","args":{"kind":"day","force":true}}},
 {"type":"stack","axis":"h","children":[
  {"type":"action","action_id":"trk.walk.2026-01-02","label":"2","style":"square","on":true,"tone":"accent",
   "plugin":{"tool":"track","args":{"tracker":"Walk Rex","date":"2026-01-02","on":false}}}]}]}`

func TestActionPlugin(t *testing.T) {
	root := mustNode(t, buttonScene)
	if _, err := Validate(root, DefaultLimits()); err != nil {
		t.Fatalf("buttons that call a plugin: %v", err)
	}
	if err := checkListPlugins(root, "bujo"); err != nil {
		t.Fatalf("in a plugin's tile: %v", err)
	}
	if err := checkListPlugins(root, ""); err == nil {
		t.Fatal("a plugin button was accepted outside a plugin's tile")
	}
	tools := ListPluginTools(root)
	if len(tools) != 2 || tools[0].Tool != "review_close" || tools[1].Tool != "track" {
		t.Fatalf("tools = %+v", tools)
	}
	call, found := ActionPlugin(root, "trk.walk.2026-01-02")
	if !found || call == nil || call.Tool != "track" || call.Args["on"] != false {
		t.Fatalf("call = %+v, found %v", call, found)
	}
	if _, found := ActionPlugin(root, "nope"); found {
		t.Fatal("found a button that is not there")
	}
	// Two buttons with one id that disagree are no plugin call.
	twice := strings.Replace(buttonScene, `"action_id":"trk.walk.2026-01-02"`, `"action_id":"day-close"`, 1)
	if call, found := ActionPlugin(mustNode(t, twice), "day-close"); !found || call != nil {
		t.Fatalf("mixed buttons: call %+v, found %v", call, found)
	}
	for name, c := range map[string]struct{ old, new, want string }{
		"a template":       {`"kind":"day"`, `"kind":"{{op_id}}"`, "fixed"},
		"an unknown style": {`"style":"square"`, `"style":"round"`, "style"},
		"a bad tool":       {`"tool":"track"`, `"tool":"Track It"`, "tool"},
	} {
		_, err := Validate(mustNode(t, strings.Replace(buttonScene, c.old, c.new, 1)), DefaultLimits())
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want one naming %q", name, err, c.want)
		}
	}
}

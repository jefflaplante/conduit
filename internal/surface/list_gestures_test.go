package surface

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The fixture a rich client's tests read too (its copy is the same file):
// a day of a journal as a plugin draws it.
func TestListJournalFixture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "list_journal.json"))
	if err != nil {
		t.Fatal(err)
	}
	root := mustNode(t, string(raw))
	if _, err := Validate(root, DefaultLimits()); err != nil {
		t.Fatalf("the journal fixture: %v", err)
	}
	if err := checkListPlugins(root, "bujo"); err != nil {
		t.Fatalf("as a plugin's tile: %v", err)
	}
	for name, c := range map[string]struct{ item, action, code string }{
		"an open task is done by a tap":      {"e1", "done", ""},
		"and marked from its menu":           {"e1", "priority", ""},
		"an event has no done":               {"e3", "done", ItemCodeNotOffered},
		"a done task is reopened":            {"e5", "reopen", ""},
		"and has no menu":                    {"e5", "priority", ItemCodeNotOffered},
		"a migrated task offers nothing":     {"e6", "done", ItemCodeNotOffered},
		"nor does its menu":                  {"e6", "explore", ItemCodeNotOffered},
		"a struck task can come back":        {"e8", "reopen", ""},
		"later is on an open task's side":    {"e2", "later", ""},
		"but not on an event's":              {"e3", "later", ItemCodeNotOffered},
		"a note can only be struck (strike)": {"e4", "strike", ""},
	} {
		if _, code := ListAction(root, "bujo-today", c.item, c.action, nil); code != c.code {
			t.Errorf("%s: code = %q, want %q", name, code, c.code)
		}
	}
}

const journalList = `{"type":"list","id":"today",
 "actions":[
  {"id":"done","label":"Done","icon":"bujo-done","pending_icon":"bujo-done","effect":"keep","plugin":{"tool":"complete","args":{"id":"{{item.ref}}"}}},
  {"id":"later","label":"Later","icon":"bujo-scheduled","plugin":{"tool":"schedule","args":{"id":"{{item.ref}}"}},
   "options":[{"label":"Next week","args":{"date":"2026-01-08"}},{"label":"Someday","args":{}},{"label":"No args"}]},
  {"id":"priority","label":"Priority","icon":"bujo-priority","plugin":{"tool":"signify","args":{"id":"{{item.ref}}","signifier":"priority"}}},
  {"id":"strike","label":"Strike","icon":"bujo-struck","local":true}],
 "trailing":["later"],"menu":["priority"],"slider":["done","later","strike"],
 "items":[
  {"id":"e1","ref":"7d1ff01f","title":"Renew the Acme certificate","icon":"bujo-task","tap":"done","signifiers":["bujo-priority","bujo-explore"]},
  {"id":"e2","ref":"9a2c0b11","title":"Call Rex","icon":"bujo-struck","struck":true,"indent":2,"menu":[]},
  {"id":"e3","ref":"0c3d4e5f","title":"Standup","icon":"bujo-event","menu":["strike"],"trailing":[]}]}`

func TestListGesturesValidate(t *testing.T) {
	if _, err := Validate(mustNode(t, journalList), DefaultLimits()); err != nil {
		t.Fatalf("the journal list: %v", err)
	}
	// Each case changes one thing in the list and names the path refused.
	for name, c := range map[string]struct{ old, new, path string }{
		"tap names no action":       {`"tap":"done"`, `"tap":"gone"`, "root.items[0].tap"},
		"menu names no action":      {`"menu":["priority"]`, `"menu":["gone"]`, "root.menu[0]"},
		"menu names one twice":      {`"menu":["priority"]`, `"menu":["priority","priority"]`, "root.menu[1]"},
		"item menu names no action": {`"menu":["strike"]`, `"menu":["gone"]`, "root.items[2].menu[0]"},
		"slider names no action":    {`"slider":["done","later","strike"]`, `"slider":["done","gone"]`, "root.slider[1]"},
		"slider is too long":        {`"slider":["done","later","strike"]`, `"slider":["done","later","strike","priority","a","b"]`, "root.slider"},
		"signifier is no icon":      {`"signifiers":["bujo-priority","bujo-explore"]`, `"signifiers":["sparkle"]`, "root.items[0].signifiers[0]"},
		"too many signifiers":       {`"signifiers":["bujo-priority","bujo-explore"]`, `"signifiers":["bujo-priority","bujo-explore","star","flag"]`, "root.items[0].signifiers"},
		"indent too deep":           {`"indent":2`, `"indent":3`, "root.items[1].indent"},
		"indent not whole":          {`"indent":2`, `"indent":1.5`, "root.items[1].indent"},
		"pending_icon with remove":  {`"pending_icon":"bujo-done","effect":"keep"`, `"pending_icon":"bujo-done","effect":"remove"`, "root.actions[0].pending_icon"},
		"pending_icon is no icon":   {`"pending_icon":"bujo-done"`, `"pending_icon":"sparkle"`, "root.actions[0].pending_icon"},
		"options without a plugin":  {`"icon":"bujo-struck","local":true`, `"icon":"bujo-struck","local":true,"options":[{"label":"A"}]`, "root.actions[3].options"},
		"option without a label":    {`{"label":"No args"}`, `{"args":{}}`, "root.actions[1].options[2].label"},
		"option with another field": {`{"label":"No args"}`, `{"label":"A","tool":"x"}`, "root.actions[1].options[2].tool"},
		"option args are checked":   {`{"label":"No args"}`, `{"label":"A","args":{"when":["x"]}}`, "root.actions[1].options[2].args.when"},
		"option args templates":     {`{"label":"No args"}`, `{"label":"A","args":{"when":"{{item.title}}"}}`, "root.actions[1].options[2].args.when"},
		"no options at all":         {`{"label":"No args"}]`, `{"label":"No args"}],"x":1`, "root.actions[1].x"},
	} {
		if !strings.Contains(journalList, c.old) {
			t.Fatalf("%s: the list has no %s", name, c.old)
		}
		_, err := Validate(mustNode(t, strings.Replace(journalList, c.old, c.new, 1)), DefaultLimits())
		if err == nil || !strings.HasPrefix(err.Error(), c.path+":") {
			t.Errorf("%s: err = %v, want one at %s", name, err, c.path)
		}
	}
	many := `"options":[` + strings.Repeat(`{"label":"A"},`, ListMaxOptions) + `{"label":"B"}]`
	bad := strings.Replace(journalList, `"local":true}],`, `"plugin":{"tool":"cancel"},`+many+`}],`, 1)
	if _, err := Validate(mustNode(t, bad), DefaultLimits()); err == nil || !strings.HasPrefix(err.Error(), "root.actions[3].options:") {
		t.Errorf("nine options: %v", err)
	}
}

// A row offers an action on a side, as its tap or in its hold menu; the
// slider adds none.
func TestListGesturesOffer(t *testing.T) {
	root := mustNode(t, journalList)
	for name, c := range map[string]struct{ item, action, code string }{
		"a side":                         {"e1", "later", ""},
		"the tap":                        {"e1", "done", ""},
		"the list's menu":                {"e1", "priority", ""},
		"the slider alone":               {"e1", "strike", ItemCodeNotOffered},
		"an empty menu of its own":       {"e2", "priority", ItemCodeNotOffered},
		"no tap":                         {"e2", "done", ItemCodeNotOffered},
		"its own menu":                   {"e3", "strike", ""},
		"its own menu replaces the list": {"e3", "priority", ItemCodeNotOffered},
		"its own empty side":             {"e3", "later", ItemCodeNotOffered},
	} {
		if _, code := ListAction(root, "today", c.item, c.action, nil); code != c.code {
			t.Errorf("%s: code = %q, want %q", name, code, c.code)
		}
	}
}

func TestListActionChoose(t *testing.T) {
	root := mustNode(t, journalList)
	n := func(i int) *int { return &i }
	later, _ := ListAction(root, "today", "e1", "later", nil)
	if len(later.Options) != 3 || later.Options[0].Label != "Next week" {
		t.Fatalf("options = %+v", later.Options)
	}
	for _, bad := range []*int{nil, n(-1), n(3)} {
		d := later
		if d.Choose(bad) {
			t.Errorf("option %v was taken", bad)
		}
	}
	d := later
	if !d.Choose(n(0)) {
		t.Fatal("option 0 was refused")
	}
	args, err := ExpandListPlugin(*d.Plugin, "e1", d.Ref, "00000000-0000-0000-0000-000000000000", "", nil)
	if err != nil || !reflect.DeepEqual(args, map[string]interface{}{"id": "7d1ff01f", "date": "2026-01-08"}) {
		t.Fatalf("args = %v, %v", args, err)
	}
	// The declaration's own call is not changed by a choice.
	if again, _ := ListAction(root, "today", "e1", "later", nil); len(again.Plugin.Args) != 1 {
		t.Errorf("the action's args were written to: %v", again.Plugin.Args)
	}
	done, _ := ListAction(root, "today", "e1", "done", nil)
	if !done.Choose(nil) || done.Choose(n(0)) {
		t.Error("an action without options takes no option")
	}
}

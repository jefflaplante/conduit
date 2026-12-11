package surface

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// listWith is a list node with the given extra top-level JSON members, one
// declared action and one row.
func listWith(extra string) string {
	if extra != "" {
		extra = "," + extra
	}
	return `{"type":"list","id":"l","actions":[{"id":"archive","label":"Archive","local":true,"effect":"remove"},{"id":"read","label":"Read","local":true,"effect":"set","set":{"unread":false}}],"items":[{"id":"m1","title":"Acme"}]` + extra + `}`
}

func TestListNodeValidation(t *testing.T) {
	long := strings.Repeat("a", ListMaxRefLen)
	for _, tc := range []struct {
		name, node, err string
	}{
		{"rows only", `{"type":"list","items":[{"id":"m1","title":"Acme"}]}`, ""},
		{"no rows", `{"type":"list","items":[],"empty":"Inbox zero"}`, ""},
		{"with actions", listWith(`"leading":["read"],"trailing":["archive"],"max_rows":4`), ""},
		{"every item field", `{"type":"list","items":[{"id":"m1","title":"Acme","subtitle":"s","preview":"p","meta":"9:41","unread":true,"flagged":false,"badge":"2","icon":"flag","tone":"warn","href":"https://example.com/a","detail":"# Body","ref":"msg-0001"}]}`, ""},
		{"every action field", `{"type":"list","id":"l","actions":[{"id":"read","label":"Read","local":true,"icon":"envelope-open","tone":"info","effect":"set","set":{"unread":false,"flagged":true},"alt_label":"Unread","alt_icon":"envelope","confirm":"Sure?"}],"items":[]}`, ""},
		{"effect defaults", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true}],"items":[]}`, ""},
		{"item sides", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true}],"items":[{"id":"m1","title":"t","leading":[],"trailing":["a"]}]}`, ""},
		{"ref alphabet", `{"type":"list","items":[{"id":"m1","title":"t","ref":"list:alpha@example.com=42"}]}`, ""},
		{"ref 200 chars", `{"type":"list","items":[{"id":"m1","title":"t","ref":"` + long + `"}]}`, ""},
		{"three a side", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true},{"id":"b","label":"B","local":true},{"id":"c","label":"C","local":true}],"trailing":["a","b","c"],"items":[]}`, ""},
		{"layout height", listWith(`"height":240`), ""},
		{"no undo window", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true,"undo":false}],"items":[]}`, ""},

		{"items missing", `{"type":"list"}`, "root.items"},
		{"item without id", `{"type":"list","items":[{"title":"t"}]}`, "root.items[0].id"},
		{"item without title", `{"type":"list","items":[{"id":"m1"}]}`, "root.items[0].title"},
		{"item id not an id", `{"type":"list","items":[{"id":"m 1","title":"t"}]}`, "root.items[0].id"},
		{"duplicate item id", `{"type":"list","items":[{"id":"m1","title":"a"},{"id":"m1","title":"b"}]}`, "root.items[1].id"},
		{"unknown item field", `{"type":"list","items":[{"id":"m1","title":"t","body":"x"}]}`, "root.items[0].body"},
		{"unread not a bool", `{"type":"list","items":[{"id":"m1","title":"t","unread":"yes"}]}`, "root.items[0].unread"},
		{"item icon unknown", `{"type":"list","items":[{"id":"m1","title":"t","icon":"rain"}]}`, "root.items[0].icon"},
		{"item href not a link", `{"type":"list","items":[{"id":"m1","title":"t","href":"mailto:a@example.com"}]}`, "root.items[0].href"},
		{"ref with a space", `{"type":"list","items":[{"id":"m1","title":"t","ref":"msg 1"}]}`, "root.items[0].ref"},
		{"ref with braces", `{"type":"list","items":[{"id":"m1","title":"t","ref":"{{item.id}}"}]}`, "root.items[0].ref"},
		{"ref with a slash", `{"type":"list","items":[{"id":"m1","title":"t","ref":"home/+/set"}]}`, "root.items[0].ref"},
		{"ref 201 chars", `{"type":"list","items":[{"id":"m1","title":"t","ref":"` + long + `a"}]}`, "root.items[0].ref"},
		{"ref not a string", `{"type":"list","items":[{"id":"m1","title":"t","ref":7}]}`, "root.items[0].ref"},
		{"detail too long", `{"type":"list","items":[{"id":"m1","title":"t","detail":"` + strings.Repeat("x", 20001) + `"}]}`, "root.items[0].detail"},

		{"action without id", `{"type":"list","id":"l","actions":[{"label":"A","local":true}],"items":[]}`, "root.actions[0].id"},
		{"action without label", `{"type":"list","id":"l","actions":[{"id":"a"}],"items":[]}`, "root.actions[0].label"},
		{"duplicate action id", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true},{"id":"a","label":"B","local":true}],"items":[]}`, "root.actions[1].id"},
		{"unknown effect", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true,"effect":"delete"}],"items":[]}`, "root.actions[0].effect"},
		{"action icon unknown", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true,"icon":"bin"}],"items":[]}`, "root.actions[0].icon"},
		{"action tone unknown", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true,"tone":"red"}],"items":[]}`, "root.actions[0].tone"},
		{"set without effect set", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true,"effect":"keep","set":{"unread":false}}],"items":[]}`, "root.actions[0].set"},
		{"set with no effect", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true,"set":{"unread":false}}],"items":[]}`, "root.actions[0].set"},
		{"effect set without set", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true,"effect":"set"}],"items":[]}`, "root.actions[0].set"},
		{"set empty", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true,"effect":"set","set":{}}],"items":[]}`, "root.actions[0].set"},
		{"set unknown flag", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true,"effect":"set","set":{"done":true}}],"items":[]}`, "root.actions[0].set.done"},
		{"set not a bool", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true,"effect":"set","set":{"unread":0}}],"items":[]}`, "root.actions[0].set.unread"},
		{"set not an object", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true,"effect":"set","set":"unread"}],"items":[]}`, "root.actions[0].set"},
		{"alt_label without set", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true,"effect":"remove","alt_label":"B"}],"items":[]}`, "root.actions[0].alt_label"},

		// The only handler so far is local. The others arrive with their
		// tiers; until then they are refused, never accepted and ignored.
		{"mqtt binding", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true,"mqtt":{"topic":"home/x/set","payload":"1"}}],"items":[]}`, "root.actions[0].mqtt"},
		{"chain binding", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true,"chain":"mail_archive"}],"items":[]}`, "root.actions[0].chain"},
		{"no handler", `{"type":"list","id":"l","actions":[{"id":"a","label":"A"}],"items":[]}`, "root.actions[0].local"},
		{"local false", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":false}],"items":[]}`, "root.actions[0].local"},
		{"local not a bool", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":"yes"}],"items":[]}`, "root.actions[0].local"},
		{"actions without a list id", `{"type":"list","actions":[{"id":"a","label":"A","local":true}],"items":[]}`, "root.id"},
		{"undo not a bool", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true,"undo":0}],"items":[]}`, "root.actions[0].undo"},
		{"urgency", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true,"urgency":"now"}],"items":[]}`, "root.actions[0].urgency"},
		{"action_instructions", listWith(`"action_instructions":"x"`), "root.action_instructions"},

		{"leading names no action", listWith(`"leading":["nope"]`), "root.leading[0]"},
		{"trailing names no action", listWith(`"trailing":["archive","nope"]`), "root.trailing[1]"},
		{"side names an action twice", listWith(`"trailing":["archive","archive"]`), "root.trailing[1]"},
		{"four a side", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true},{"id":"b","label":"B","local":true},{"id":"c","label":"C","local":true},{"id":"d","label":"D","local":true}],"leading":["a","b","c","d"],"items":[]}`, "root.leading"},
		{"side not strings", listWith(`"leading":[1]`), "root.leading[0]"},
		{"item side names no action", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true}],"items":[{"id":"m1","title":"t","trailing":["b"]}]}`, "root.items[0].trailing[0]"},
		{"item side too long", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true},{"id":"b","label":"B","local":true},{"id":"c","label":"C","local":true},{"id":"d","label":"D","local":true}],"items":[{"id":"m1","title":"t","leading":["a","b","c","d"]}]}`, "root.items[0].leading"},
		{"sides with no actions", `{"type":"list","leading":["a"],"items":[]}`, "root.leading[0]"},

		{"max_rows zero", listWith(`"max_rows":0`), "root.max_rows"},
		{"max_rows 51", listWith(`"max_rows":51`), "root.max_rows"},
		{"max_rows fraction", listWith(`"max_rows":4.5`), "root.max_rows"},
		{"leaf", listWith(`"children":[]`), "root.children"},
		{"unknown prop", listWith(`"rows":[]`), "root.rows"},
	} {
		_, err := Validate(mustNode(t, tc.node), DefaultLimits())
		switch {
		case tc.err == "" && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case tc.err != "" && err == nil:
			t.Errorf("%s: accepted, want an error at %s", tc.name, tc.err)
		case tc.err != "" && !strings.HasPrefix(err.Error(), tc.err+":"):
			t.Errorf("%s: err = %v, want one at %s", tc.name, err, tc.err)
		}
	}
}

// The fixture is shared with the Aegis tests, which decode the same file.
func TestListMailFixture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "list_mail.json"))
	if err != nil {
		t.Fatal(err)
	}
	node := mustNode(t, string(raw))
	st, err := Validate(node, DefaultLimits())
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}
	// A list's actions are not action nodes: no tap on one becomes a turn.
	if st.Nodes != 1 || len(st.Actions) != 0 {
		t.Fatalf("stats = %+v", st)
	}
	// A household member's tile validates against the built-in types alone.
	lim := DefaultLimits()
	lim.BuiltinOnly = true
	if _, err := Validate(node, lim); err != nil {
		t.Fatalf("Validate, built-in only: %v", err)
	}
}

// The usual limits bound a list: rows, and the size of one op.
func TestListNodeLimits(t *testing.T) {
	lim := DefaultLimits()
	lim.MaxItems = 2
	n := mustNode(t, `{"type":"list","items":[{"id":"a","title":"a"},{"id":"b","title":"b"},{"id":"c","title":"c"}]}`)
	if _, err := Validate(n, lim); err == nil || !strings.HasPrefix(err.Error(), "root.items:") {
		t.Fatalf("three rows with a limit of two: %v", err)
	}
}

func TestListIconsAndDocs(t *testing.T) {
	seen := map[string]bool{}
	for _, name := range ListIcons {
		if seen[name] {
			t.Errorf("icon %q is listed twice", name)
		}
		seen[name] = true
		if contains(WeatherIcons, name) {
			t.Errorf("icon %q is also a weather icon", name)
		}
		if !strings.Contains(nodeNotes["list"], name) {
			t.Errorf("the list note does not name icon %q", name)
		}
	}
	if len(ListIcons) != 16 {
		t.Errorf("%d list icons, want 16", len(ListIcons))
	}
	for name, text := range map[string]string{"index": SchemaIndex(), "member index": SchemaIndexBuiltin()} {
		if !strings.Contains(text, "- list: ") || !strings.Contains(text, "lists") {
			t.Errorf("%s does not offer the list node and its guide", name)
		}
	}
	d := Describe([]string{"list"}, "lists")
	for _, want := range []string{"items*=[{", "ref=ref", "set={unread=bool, flagged=bool}", "max_rows=number", "local=bool", "undo=bool", "Guide lists: "} {
		if !strings.Contains(d, want) {
			t.Errorf("describe list lacks %q:\n%s", want, d)
		}
	}
	for _, binding := range []string{"mqtt=", "chain=", "urgency="} {
		if strings.Contains(d, binding) {
			t.Errorf("describe list offers %q, which nothing runs yet", binding)
		}
	}
}

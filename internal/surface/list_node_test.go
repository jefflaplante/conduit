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
		{"item icon unknown", `{"type":"list","items":[{"id":"m1","title":"t","icon":"anvil"}]}`, "root.items[0].icon"},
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
		{"mqtt binding", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true,"mqtt":{"topic":"home/x/set","payload":"1"}}],"items":[]}`, "root.actions[0]"},
		{"chain binding", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true,"chain":"mail_archive"}],"items":[]}`, "root.actions[0]"},
		{"no handler", `{"type":"list","id":"l","actions":[{"id":"a","label":"A"}],"items":[]}`, "root.actions[0]"},
		{"local false", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":false}],"items":[]}`, "root.actions[0]"},
		{"local not a bool", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":"yes"}],"items":[]}`, "root.actions[0].local"},
		{"actions without a list id", `{"type":"list","actions":[{"id":"a","label":"A","local":true}],"items":[]}`, "root.id"},
		{"undo not a bool", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true,"undo":0}],"items":[]}`, "root.actions[0].undo"},
		{"urgency without agent", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true,"urgency":"now"}],"items":[]}`, "root.actions[0].urgency"},
		{"agent action", `{"type":"list","id":"l","action_instructions":"file: move the message to Filed","actions":[{"id":"file","label":"File","agent":true,"urgency":"now","effect":"remove"}],"items":[]}`, ""},
		{"action_instructions too long", listWith(`"action_instructions":"` + strings.Repeat("x", MaxListActionInstructions+1) + `"`), "root.action_instructions"},
		{"agent and local", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","local":true,"agent":true}],"items":[]}`, "root.actions[0]"},
		{"bad urgency", `{"type":"list","id":"l","actions":[{"id":"a","label":"A","agent":true,"urgency":"asap"}],"items":[]}`, "root.actions[0].urgency"},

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

// A list whose actions the agent handles; shared with the Aegis tests too.
func TestListAgentFixture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "list_agent.json"))
	if err != nil {
		t.Fatal(err)
	}
	node := mustNode(t, string(raw))
	if _, err := Validate(node, DefaultLimits()); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	for action, want := range map[string]string{"file": ListUrgencyNow, "star": ListUrgencySoon, "later": ListUrgencyLazy} {
		decl, code := ListAction(node, "inbox", "m1", action, nil)
		if code != "" || !decl.Agent || decl.Urgency != want || decl.Local {
			t.Errorf("%s = %+v (%s), want an agent action with urgency %s", action, decl, code, want)
		}
	}
	if decl, _ := ListAction(node, "inbox", "m1", "read", nil); decl.Agent || decl.Urgency != "" || !decl.Local {
		t.Errorf("read = %+v", decl)
	}
	if got := ListActionInstructions(node, "inbox"); !strings.HasPrefix(got, "file: move the message") {
		t.Errorf("action_instructions = %q", got)
	}
	if !HasListActions(node) {
		t.Error("HasListActions is false")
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
	if len(ListIcons) != 27 {
		t.Errorf("%d list icons, want 27", len(ListIcons))
	}
	for name, text := range map[string]string{"index": SchemaIndex(), "member index": SchemaIndexBuiltin()} {
		if !strings.Contains(text, "- list: ") || !strings.Contains(text, "lists") {
			t.Errorf("%s does not offer the list node and its guide", name)
		}
	}
	d := Describe([]string{"list"}, "lists")
	for _, want := range []string{"items*=[{", "ref=ref", "set={unread=bool, flagged=bool}", "max_rows=number", "local=bool", "mqtt=", "chain=", "conduit chain approve", "chains/<name>.json", "undo=bool", "Guide lists: "} {
		if !strings.Contains(d, want) {
			t.Errorf("describe list lacks %q:\n%s", want, d)
		}
	}
	for _, want := range []string{"agent=bool", "urgency=now|soon|lazy", "action_instructions=", `Widget action "resolve"`, `Widget action "pending"`, "Needs your approval"} {
		if !strings.Contains(d, want) {
			t.Errorf("describe list lacks %q:\n%s", want, d)
		}
	}
}

// A list action's mqtt binding takes three templates and nothing else, and
// no row can widen the topic or break out of the payload.
func TestListMQTTTemplates(t *testing.T) {
	list := func(action, items string) string {
		return `{"type":"list","id":"l","actions":[` + action + `],"items":[` + items + `]}`
	}
	withRef := `{"id":"m1","title":"t","ref":"msg-0001"}`
	for _, tc := range []struct{ name, node, err string }{
		{"plain", list(`{"id":"a","label":"A","mqtt":{"topic":"home/office/lamp/set","payload":"ON"}}`, withRef), ""},
		{"all three", list(`{"id":"a","label":"A","mqtt":{"topic":"home/mail/{{item.id}}/set","payload":"{\"ref\":\"{{item.ref}}\",\"op\":\"{{op_id}}\"}"}}`, withRef), ""},
		{"chain", list(`{"id":"a","label":"A","chain":"file-mail"}`, withRef), ""},
		{"ref template, row without ref", list(`{"id":"a","label":"A","mqtt":{"topic":"home/x/set","payload":"{{item.ref}}"}}`, `{"id":"m1","title":"t"}`), "root.items[0]"},
		{"unknown template", list(`{"id":"a","label":"A","mqtt":{"topic":"home/x/set","payload":"{{item.title}}"}}`, withRef), "root.actions[0].mqtt.payload"},
		{"spaced template", list(`{"id":"a","label":"A","mqtt":{"topic":"home/x/set","payload":"{{ item.id }}"}}`, withRef), "root.actions[0].mqtt.payload"},
		{"unclosed template", list(`{"id":"a","label":"A","mqtt":{"topic":"home/{{item.id/set","payload":"1"}}`, withRef), "root.actions[0].mqtt.topic"},
		{"wildcard topic", list(`{"id":"a","label":"A","mqtt":{"topic":"home/#","payload":"1"}}`, withRef), "root.actions[0].mqtt"},
		{"no payload", list(`{"id":"a","label":"A","mqtt":{"topic":"home/x/set"}}`, withRef), "root.actions[0].mqtt"},
		{"unknown mqtt field", list(`{"id":"a","label":"A","mqtt":{"topic":"home/x/set","payload":"1","retain":true}}`, withRef), "root.actions[0].mqtt"},
		{"chain not a name", list(`{"id":"a","label":"A","chain":"../etc/passwd"}`, withRef), "root.actions[0].chain"},
		{"chain not a string", list(`{"id":"a","label":"A","chain":{"name":"x"}}`, withRef), "root.actions[0].chain"},
		{"two handlers", list(`{"id":"a","label":"A","chain":"x","mqtt":{"topic":"home/x/set","payload":"1"}}`, withRef), "root.actions[0]"},
	} {
		_, err := Validate(mustNode(t, tc.node), DefaultLimits())
		switch {
		case tc.err == "" && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case tc.err != "" && err == nil:
			t.Errorf("%s: accepted, want an error at %s", tc.name, tc.err)
		case tc.err != "" && !strings.HasPrefix(err.Error(), tc.err):
			t.Errorf("%s: err = %v, want one at %s", tc.name, err, tc.err)
		}
	}

	b := MQTTBinding{Topic: "home/mail/{{item.id}}/set", Payload: `{"ref":"{{item.ref}}","op":"{{op_id}}"}`}
	op := "00000000-0000-4000-8000-000000000001"
	got, err := ExpandListMQTT(b, "m1", "msg-0001", op)
	if err != nil || got.Topic != "home/mail/m1/set" || got.Payload != `{"ref":"msg-0001","op":"`+op+`"}` {
		t.Fatalf("expanded = %+v, %v", got, err)
	}
	for _, bad := range []struct{ name, item, ref, op string }{
		{"slash in id", "a/b", "msg-0001", op},
		{"wildcard id", "+", "msg-0001", op},
		{"hash id", "#", "msg-0001", op},
		{"quote in ref", "m1", `x","state":"ON`, op},
		{"brace in ref", "m1", "{{op_id}}", op},
		{"space in ref", "m1", "a b", op},
		{"slash in ref", "m1", "a/b", op},
		{"op not an id", "m1", "msg-0001", `1","x":"y`},
		{"no ref", "m1", "", op},
	} {
		if out, err := ExpandListMQTT(b, bad.item, bad.ref, bad.op); err == nil {
			t.Errorf("%s: expanded to %+v", bad.name, out)
		}
	}
}

// A scene that names a chain is written only when the owner's allowlist
// has the chain; a tile already saved is loaded whatever the list says.
func TestListChainAllowlistAtPut(t *testing.T) {
	root := mustNode(t, `{"type":"stack","children":[{"type":"list","id":"l","actions":[{"id":"a","label":"A","chain":"file-mail"}],"items":[{"id":"m1","title":"t"}]}]}`)
	put := func(s *Store, restated bool) error {
		_, err := s.Apply("k", &Op{Op: OpWidgetPut, Restated: restated, Widget: &Widget{ID: "w", Title: "W", Root: root}})
		return err
	}
	s := NewStore(DefaultLimits(), 0)
	err := put(s, false)
	if err == nil || !strings.Contains(err.Error(), "may not be run by a tap") || !strings.HasPrefix(err.Error(), "root.children[0].actions[0].chain:") {
		t.Fatalf("no allowlist: err = %v", err)
	}
	if _, err := s.Apply("k", &Op{Op: OpCanvasSet, Canvas: &Canvas{Root: root}}); err == nil || !strings.Contains(err.Error(), "may not be run by a tap") {
		t.Fatalf("canvas: err = %v", err)
	}
	s.SetTapChains(testTapGate{"other": true})
	if err := put(s, false); err == nil {
		t.Fatal("a chain not on the list was written")
	}
	if err := put(s, true); err != nil {
		t.Fatalf("a restated tile was refused: %v", err)
	}
	s.SetTapChains(testTapGate{"file-mail": true})
	if err := put(s, false); err != nil {
		t.Fatalf("a listed chain was refused: %v", err)
	}

	// The hub gives the list to sessions and the owner's home, never to a
	// member's home.
	h := NewHub(NewStore(DefaultLimits(), 0))
	h.SetTapChains(testTapGate{"file-mail": true})
	if _, err := h.ApplyHome(&Op{Op: OpWidgetPut, Widget: &Widget{ID: "w", Title: "W", Root: root}}); err != nil {
		t.Fatalf("owner home: %v", err)
	}
	if _, err := h.ApplyMemberHome("m_rex", &Op{Op: OpWidgetPut, Widget: &Widget{ID: "w", Title: "W", Root: root}}); err == nil || !strings.Contains(err.Error(), "may not be run by a tap") {
		t.Fatalf("member home: err = %v", err)
	}
}

// testTapGate approves the chains it names.
type testTapGate map[string]bool

func (g testTapGate) CheckTapChain(name string) TapChainVerdict {
	if g[name] {
		return TapChainVerdict{SHA256: "ok"}
	}
	return TapChainVerdict{Reason: "the owner has not approved it", NeedsApproval: true}
}

func (g testTapGate) ApproveTapChain(name, _ string) error { g[name] = true; return nil }

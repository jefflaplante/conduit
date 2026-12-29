package surface

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"
)

// memberDropped names, for each node type a member's copy keeps, the
// properties it drops on purpose. A property of the schema that is in
// neither list fails TestMemberPropsCoverSchema: decide which it is.
var memberDropped = map[string]string{
	"image":             "path url",
	"status_list.items": "href",
	"checklist.items":   "href",
	"timeline.events":   "href",
	"table":             "row_links",
	"kv.pairs":          "href",
	"flapboard":         "detail compose",
	"list":              "actions leading trailing menu slider compose action_instructions",
	"list.items":        "href detail ref leading trailing tap menu sheet input_text",
	"list.items.image":  "path url",
}

func TestMemberPropsCoverSchema(t *testing.T) {
	var check func(path string, props map[string]propSpec, keep drawnProps)
	check = func(path string, props map[string]propSpec, keep drawnProps) {
		drop := map[string]bool{}
		for _, k := range strings.Fields(memberDropped[path]) {
			drop[k] = true
			if _, ok := props[k]; !ok {
				t.Errorf("%s.%s: dropped but not in the schema", path, k)
			}
		}
		for k, ps := range props {
			nested, kept := keep[k]
			if kept == drop[k] {
				t.Errorf("%s.%s: say in memberProps or memberDropped whether a member's copy keeps it", path, k)
			}
			if kept && ps.item != nil {
				if nested == nil {
					t.Errorf("%s.%s: an object, needs its own list of drawn fields", path, k)
					continue
				}
				check(path+"."+k, ps.item, nested)
			}
		}
		for k := range keep {
			if _, ok := props[k]; !ok {
				t.Errorf("%s.%s: kept but not in the schema", path, k)
			}
		}
	}
	for typ, spec := range specs {
		keep, known := memberProps[typ]
		if known == memberLeftOut[typ] {
			t.Errorf("%s: say in memberProps or memberLeftOut whether a member's copy keeps it", typ)
			continue
		}
		if known {
			check(typ, spec.props, keep)
		}
	}
	for k := range layoutProps {
		if _, ok := drawnAlways[k]; !ok {
			t.Errorf("layout property %s is not kept", k)
		}
	}
}

// busyScene uses every way a plugin's scene can hold more than it draws.
// Every such string says HIDDEN, every drawn one DRAWN.
const busyScene = `{"type":"stack","id":"HIDDEN-root","href":"https://example.com/HIDDEN","children":[
 {"type":"list","id":"HIDDEN-list","empty":"DRAWN-empty","action_instructions":"HIDDEN",
  "actions":[{"id":"HIDDEN-act","label":"HIDDEN","confirm":"HIDDEN","plugin":{"tool":"HIDDEN_tool","args":{"id":"HIDDEN"}}},
             {"id":"HIDDEN-mqtt","label":"HIDDEN","mqtt":{"topic":"HIDDEN/topic","payload":"HIDDEN"}}],
  "leading":["HIDDEN-act"],"trailing":["HIDDEN-act"],"menu":["HIDDEN-act"],"slider":["HIDDEN-act"],
  "compose":{"placeholder":"HIDDEN","plugin":{"tool":"HIDDEN_tool","args":{"t":"{{input.text}}"}}},
  "items":[{"id":"HIDDEN-row","title":"DRAWN-title","subtitle":"DRAWN-sub","ref":"HIDDEN-ref","href":"https://example.com/HIDDEN","detail":"HIDDEN",
            "tap":"HIDDEN-act","menu":["HIDDEN-act"],"trailing":["HIDDEN-act"],"sheet":{"view":"HIDDEN","args":{"id":"HIDDEN"}},"input_text":"HIDDEN",
            "image":{"url":"https://example.com/HIDDEN.png","media":"0123456789ab.png","alt":"DRAWN-alt"},"bar":{"parts":[{"value":0.5,"tone":"ok"}],"label":"DRAWN-bar"},
            "added_later":"HIDDEN"},
           {"id":"HIDDEN-row2","title":"DRAWN-second","image":{"url":"https://example.com/HIDDEN.png"}}]},
 {"type":"action","action_id":"HIDDEN-button","label":"HIDDEN","plugin":{"tool":"HIDDEN_tool","args":{"a":"HIDDEN"}},"form":[{"name":"HIDDEN","label":"HIDDEN","kind":"text"}]},
 {"type":"stack","children":[{"type":"slider","id":"HIDDEN-slider","label":"HIDDEN","value":1,"plugin":{"tool":"HIDDEN_tool","args":{"v":"{{input.value}}"}}}]},
 {"type":"html","value":"HIDDEN"},
 {"type":"link","label":"DRAWN-link","detail":"DRAWN-source","href":"https://example.com/HIDDEN"},
 {"type":"markdown","value":"DRAWN-md [DRAWN-words](https://example.com/HIDDEN(1) \"HIDDEN )\") ![DRAWN-pic](<https://example.com/a)HIDDEN>) <a href=\"HIDDEN>\">DRAWN-tag</a> <!-- HIDDEN --> [DRAWN-r][x]\n\n[x]: https://example.com/HIDDEN 'HIDDEN'\n"},
 {"type":"flapboard","id":"HIDDEN-board","rows":1,"cols":1,"cells":[[1]],"caption":"DRAWN-cap","detail":"HIDDEN",
  "compose":{"text":"HIDDEN","actions":[{"id":"HIDDEN","label":"HIDDEN","plugin":{"tool":"HIDDEN_tool","args":{}}}]}},
 {"type":"image","url":"https://example.com/HIDDEN.png","media":"ba9876543210.png","caption":"DRAWN-photo"},
 {"type":"table","columns":["DRAWN-c"],"rows":[["DRAWN-cell"]],"row_links":["https://example.com/HIDDEN"]},
 {"type":"kv","pairs":[{"k":"DRAWN-k","v":"DRAWN-v","href":"https://example.com/HIDDEN"}]},
 {"type":"checklist","items":[{"id":"HIDDEN-check","label":"DRAWN-check","done":true}]},
 {"type":"graph","nodes":[{"id":"HIDDEN-a","label":"DRAWN-a"},{"id":"HIDDEN-b"}],"edges":[{"from":"HIDDEN-a","to":"HIDDEN-b"},{"from":"HIDDEN-a","to":"HIDDEN-gone"}]},
 {"type":"spans","lanes":[{"id":"HIDDEN-lane","label":"DRAWN-lane"}],"from":"2027-01-01T00:00:00Z","to":"2027-01-01T08:00:00Z","spans":[{"lane":"HIDDEN-lane","from":"2027-01-01T01:00:00Z","to":"2027-01-01T02:00:00Z"}]},
 {"type":"text","value":"DRAWN-text","style":{"x":"HIDDEN"},"added_later":{"x":"HIDDEN"}},
 {"type":"entity","entity":"light.hidden_lamp","label":"HIDDEN"},
 {"type":"camera","camera":"HIDDENcam","label":"HIDDEN"},
 {"type":"camera_wall","cameras":[{"camera":"HIDDENcam","label":"HIDDEN"}],"lead":"HIDDENcam"},
 {"type":"camera_timeline","cameras":[{"camera":"HIDDENcam","label":"HIDDEN"}]},
 {"type":"acme_card","value":"HIDDEN"}
]}`

func TestPluginViewForMemberKeepsOnlyWhatIsDrawn(t *testing.T) {
	var root Node
	if err := json.Unmarshal([]byte(busyScene), &root); err != nil {
		t.Fatal(err)
	}
	before, _ := json.Marshal(root)
	out := PluginViewForMember(root, func(id string) bool { return id == PluginTileGrant })
	raw, _ := json.Marshal(out)
	got := string(raw)
	if i := strings.Index(strings.ToLower(got), "hidden"); i >= 0 {
		t.Errorf("the copy holds something that is not drawn: …%s", got[max(0, i-80):min(len(got), i+60)])
	}
	for _, s := range []string{`"mqtt"`, `"plugin"`, `"args"`, `"ref"`, `"actions"`, `"href"`, `"sheet"`, "{{", "https:"} {
		if strings.Contains(got, s) {
			t.Errorf("the copy holds %s", s)
		}
	}
	for _, w := range strings.FieldsFunc(busyScene, func(r rune) bool {
		return !(r == '-' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z')
	}) {
		if strings.HasPrefix(w, "DRAWN-") && !strings.Contains(got, w) {
			t.Errorf("the copy lost %s", w)
		}
	}
	if after, _ := json.Marshal(root); string(after) != string(before) {
		t.Error("the owner's scene was changed")
	}
	// Clients still get a scene the schema accepts, whose pictures count.
	ids := MediaIDs(out)
	sort.Strings(ids)
	if strings.Join(ids, ",") != "0123456789ab.png,ba9876543210.png" {
		t.Errorf("media = %v", ids)
	}
	if edges := asObjects(findType(out, "graph")["edges"]); len(edges) != 1 || edges[0]["from"] != "r1" || edges[0]["to"] != "r2" {
		t.Errorf("edges = %v", edges)
	}
	if n := strings.Count(got, UnavailableText); n != 5 { // the device, the three camera nodes, the unknown node
		t.Errorf("%d nodes are unavailable, want 5", n)
	}
	// The cameras switch alone shows no recordings.
	cams, _ := json.Marshal(PluginViewForMember(root, func(id string) bool { return id == PluginTileGrant || id == CameraGrant }))
	if !strings.Contains(string(cams), "camera_wall") || strings.Contains(string(cams), "camera_timeline") {
		t.Errorf("cameras without recordings: %s", cams)
	}
	// Granted devices and cameras show, by the same rules as elsewhere.
	all, _ := json.Marshal(PluginViewForMember(root, func(string) bool { return true }))
	if !strings.Contains(string(all), "light.hidden_lamp") || !strings.Contains(string(all), "HIDDENcam") {
		t.Error("a granted device or camera is not shown")
	}
}

func findType(n Node, typ string) Node {
	if n["type"] == typ {
		return n
	}
	for _, k := range asObjects(n["children"]) {
		if f := findType(k, typ); f != nil {
			return f
		}
	}
	return nil
}

func TestPluginViewForMemberOfControlsOrANote(t *testing.T) {
	for name, root := range map[string]Node{
		"only a button": {"type": "action", "action_id": "go", "label": "Go"},
		"only buttons":  {"type": "stack", "children": []interface{}{map[string]interface{}{"type": "action", "action_id": "go", "label": "Go"}}},
		"a note":        {"type": "text", "id": PluginNoteID, "value": "acme: /srv/acme failed"},
		"no type":       {"value": "x"},
	} {
		if raw, _ := json.Marshal(PluginViewForMember(root, nil)); string(raw) != `{"style":"caption","type":"text","value":"Unavailable"}` {
			t.Errorf("%s: %s", name, raw)
		}
	}
	if PluginViewForMember(nil, nil) != nil {
		t.Error("no scene made one")
	}
}

func TestPlainMarkdown(t *testing.T) {
	for in, want := range map[string]string{
		"# Title\n\n- **bold** `code` a < b > c": "# Title\n\n- **bold** `code` a < b > c",
		"[a](http://x/y) b":                      "[a] b",
		"[a](http://x/it's) b":                   "[a] b",
		`[a](http://x "t (") b`:                  "[a] b",
		"[a](http://x\nb\n\nc":                   "[a]\n\nc",
		"<https://x/secret> b":                   " b",
		"a <!-- never closed":                    "a ",
		"[k]: http://x\nb":                       "\nb",
	} {
		if got := plainMarkdown(in); got != want {
			t.Errorf("%q = %q, want %q", in, got, want)
		}
	}
}

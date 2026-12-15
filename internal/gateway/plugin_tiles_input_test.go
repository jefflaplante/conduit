package gateway

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// A notes plugin as a shell script: notes are lines "<id> <title>" in
// $ACME_DIR/tasks. `add` appends the typed line (it fails on the word
// "nope"), `rename` rewrites one, `clear` empties the file. The view is a
// button over a list with a compose line and an action that asks for text.
const notesPlugin = `#!/bin/sh
D="$ACME_DIR"
case "$2" in
manifest) cat <<'JSON'
{"protocol":1,"name":"acme","version":"0.1","description":"Acme notes.","guide":"Use acme_*.",
 "tools":[{"name":"add","description":"Add.","input_schema":{"type":"object"},"effect":"write","changes":["today"]},
          {"name":"rename","description":"Rename.","input_schema":{"type":"object"},"effect":"write","changes":["today"]},
          {"name":"clear","description":"Clear.","input_schema":{"type":"object"},"effect":"write","changes":["today"]}],
 "views":[{"name":"today","title":"Today","description":"Notes."}]}
JSON
;;
view)
  printf '{"ok":true,"root":{"type":"stack","children":['
  printf '{"type":"action","action_id":"clear","label":"Clear","style":"square","on":true,"plugin":{"tool":"clear","args":{"all":true}}},'
  printf '{"type":"list","id":"today","compose":{"placeholder":"Add a note","plugin":{"tool":"add","args":{"text":"{{input.text}}","op":"{{op_id}}"}}},'
  printf '"actions":[{"id":"rewrite","label":"Rewrite","effect":"keep","undo":false,"input":{"placeholder":"Again"},"plugin":{"tool":"rename","args":{"id":"{{item.ref}}","text":"{{input.text}}"}}}],'
  printf '"trailing":["rewrite"],"items":['
  sep=""
  while read id title; do printf '%s{"id":"%s","title":"%s","ref":"%s"}' "$sep" "$id" "$title" "$id"; sep=","; done < "$D/tasks"
  printf ']}]}}\n'
;;
call)
  req=$(cat); echo "$req" >> "$D/calls"
  text=$(printf '%s' "$req" | sed -n 's/.*"text":"\([^"]*\)".*/\1/p')
  case "$req" in
  *'"tool":"clear"'*) : > "$D/tasks";;
  *'"tool":"rename"'*)
    id=$(printf '%s' "$req" | sed -n 's/.*"id":"\([a-z0-9]*\)".*/\1/p')
    sed "s/^$id .*/$id $text/" "$D/tasks" > "$D/tasks.new"; mv "$D/tasks.new" "$D/tasks";;
  *)
    if [ "$text" = nope ]; then echo '{"ok":false,"error":"that line cannot be kept"}'; exit 0; fi
    n=$(wc -l < "$D/tasks" | tr -d ' ')
    echo "n$n $text" >> "$D/tasks";;
  esac
  echo '{"ok":true,"content":"Done.","changed":["today"]}'
;;
*) exit 2;;
esac
`

func (h *pluginTileHarness) compose(text string) map[string]interface{} {
	h.t.Helper()
	h.gw.handleSurfaceCompose(h.owner, &protocol.SurfaceCompose{
		Scope: "home", WidgetID: acmeToday, NodeID: "today", Text: text, OpID: h.opID(),
	})
	return nextOfType(h.t, h.owner, string(protocol.TypeSurfaceItemResult))
}

// listTitles is the titles of the tile's list, which sits under a stack.
func (h *pluginTileHarness) listTitles() string {
	h.t.Helper()
	w, _ := h.hub.HomeWidget(acmeToday)
	raw, _ := json.Marshal(w.Root)
	var root struct {
		Children []struct {
			Items []struct{ Title string }
		}
	}
	_ = json.Unmarshal(raw, &root)
	var out []string
	for _, c := range root.Children {
		for _, it := range c.Items {
			out = append(out, it.Title)
		}
	}
	return strings.Join(out, ",")
}

func (h *pluginTileHarness) calls() string {
	raw, _ := os.ReadFile(filepath.Join(h.dir, "calls"))
	return string(raw)
}

// A line typed into a list's compose line is given to the plugin's tool
// with no undo window, once however often the frame is sent.
func TestPluginTileCompose(t *testing.T) {
	h := newPluginTileHarnessWith(t, notesPlugin, []string{"today"}, nil)
	h.writeTasks("t1 Water plants\n")
	h.draw()
	composeKey := itemKey{acmeToday, "today", surface.ComposeItemID}

	// Cleaned: the tab is a space, the bell and the ends are gone. Text
	// that looks like a template stays text.
	res := h.compose("  Call Rex\tat {{item.ref}}\a ")
	wantResult(t, res, true, surface.ItemQueued, "")
	if ms, _ := res["undo_ms"].(float64); ms != 0 {
		t.Fatalf("a compose line has no undo window: undo_ms = %v", ms)
	}
	if st := h.gw.itemActions.q.stateOf(composeKey); st.Pending != surface.ComposeAction {
		t.Fatalf("waiting compose state = %+v", st)
	}
	// Due at once: no clock is moved.
	if n := h.run(); n != 1 {
		t.Fatalf("ran %d entries", n)
	}
	if got := h.listTitles(); got != "Water plants,Call Rex at {{item.ref}}" {
		t.Fatalf("after the line the tile shows %q", got)
	}
	if !strings.Contains(h.calls(), `"text":"Call Rex at {{item.ref}}"`) || !strings.Contains(h.calls(), `"op":"00000000-0000-4000-8000-`) {
		t.Fatalf("call request = %s", h.calls())
	}
	if st := h.gw.itemActions.q.stateOf(composeKey); !st.Empty() {
		t.Fatalf("a sent line leaves no state: %+v", st)
	}

	// The same frame again changes nothing.
	h.ops--
	wantResult(t, h.compose("Call Rex again"), true, protocol.ItemResultDuplicate, "")
	if n := h.run(); n != 0 {
		t.Fatalf("a duplicate ran %d entries", n)
	}

	// A tool failure is the line's state, with the plugin's reason.
	wantResult(t, h.compose("nope"), true, surface.ItemQueued, "")
	h.run()
	if st := h.gw.itemActions.q.stateOf(composeKey); st.Failed != surface.ComposeAction || st.Reason != "that line cannot be kept" {
		t.Fatalf("failed compose state = %+v", st)
	}

	for name, text := range map[string]string{"empty": "", "only spaces": " \t\n", "too long": strings.Repeat("x", surface.ListMaxInput+1)} {
		wantResult(t, h.compose(text), false, "", surface.ItemCodeBadInput)
		_ = name
	}
	// A list with no compose line, and a tile that is not a plugin's.
	h.gw.handleSurfaceCompose(h.owner, &protocol.SurfaceCompose{WidgetID: acmeToday, NodeID: "other", Text: "x", OpID: h.opID()})
	wantResult(t, nextOfType(t, h.owner, string(protocol.TypeSurfaceItemResult)), false, "", surface.ItemCodeUnknownAction)
	h.gw.handleSurfaceCompose(h.owner, &protocol.SurfaceCompose{WidgetID: "inbox", NodeID: "rows", Text: "x", OpID: h.opID()})
	wantResult(t, nextOfType(t, h.owner, string(protocol.TypeSurfaceItemResult)), false, "", surface.ItemCodeUnknownItem)
	// Only a connection that runs row actions may send one.
	other := h.connect("guest", true)
	h.gw.handleSurfaceCompose(other, &protocol.SurfaceCompose{WidgetID: acmeToday, NodeID: "today", Text: "x", OpID: h.opID()})
	wantResult(t, nextOfType(t, other, string(protocol.TypeSurfaceItemResult)), false, "", protocol.ItemCodeForbidden)
}

// The tool policy judges a compose line like a swipe.
func TestPluginTileComposePolicy(t *testing.T) {
	h := newPluginTileHarnessWith(t, notesPlugin, []string{"today"}, map[string]string{"plugin.acme.add": "ask"})
	wantResult(t, h.compose("Call Rex"), false, "", protocol.ItemCodeNotAllowed)
	if h.calls() != "" {
		t.Fatalf("a refused line reached the plugin: %s", h.calls())
	}
}

// An action that asks for text runs with it, and only with it.
func TestPluginTileActionInput(t *testing.T) {
	h := newPluginTileHarnessWith(t, notesPlugin, []string{"today"}, nil)
	h.writeTasks("t1 Water plants\n")
	h.draw()
	send := func(text string) map[string]interface{} {
		h.gw.handleSurfaceItemAction(h.owner, &protocol.SurfaceItemAction{
			Scope: "home", WidgetID: acmeToday, NodeID: "today", ItemID: "t1", Action: "rewrite", OpID: h.opID(), Text: text,
		})
		return nextOfType(t, h.owner, string(protocol.TypeSurfaceItemResult))
	}
	wantResult(t, send(""), false, "", surface.ItemCodeBadInput)
	wantResult(t, send("Water the ferns"), true, surface.ItemQueued, "")
	h.run()
	if got := h.listTitles(); got != "Water the ferns" {
		t.Fatalf("after the rewrite the tile shows %q", got)
	}
	if !strings.Contains(h.calls(), `"args":{"id":"t1","text":"Water the ferns"}`) {
		t.Fatalf("call request = %s", h.calls())
	}
}

// waitFrameOf waits for the next frame of a type sent to c.
func waitFrameOf(t *testing.T, c *Client, typ string) map[string]interface{} {
	t.Helper()
	for i := 0; i < 16; i++ {
		if out := waitFrame(t, c); out["type"] == typ {
			return out
		}
	}
	t.Fatalf("no %s frame was sent", typ)
	return nil
}

// A button of a plugin's tile calls the plugin's tool: no turn, the tile
// drawn again before the ack.
func TestPluginTileButton(t *testing.T) {
	h := newPluginTileHarnessWith(t, notesPlugin, []string{"today"}, nil)
	h.owner.Owner = true
	ev := &protocol.SurfaceEvent{ActionID: "clear", WidgetID: acmeToday, RequestID: "r1"}
	if !h.gw.runPluginButton(context.Background(), h.owner, "", ev) {
		t.Fatal("the button was not taken as a plugin call")
	}
	ack := waitFrameOf(t, h.owner, string(protocol.TypeSurfaceAck))
	if ok, _ := ack["ok"].(bool); !ok || ack["action_id"] != "clear" || ack["request_id"] != "r1" {
		t.Fatalf("ack = %v", ack)
	}
	if got := h.listTitles(); got != "" {
		t.Fatalf("after the button the tile shows %q", got)
	}
	if !strings.Contains(h.calls(), `"tool":"clear"`) || !strings.Contains(h.calls(), `"all":true`) {
		t.Fatalf("call request = %s", h.calls())
	}

	// Not a plugin button: an unknown action, another tile, a member.
	for name, e := range map[string]*protocol.SurfaceEvent{
		"unknown action": {ActionID: "nope", WidgetID: acmeToday},
		"no tile":        {ActionID: "clear"},
		"another tile":   {ActionID: "clear", WidgetID: "inbox"},
	} {
		if h.gw.runPluginButton(context.Background(), h.owner, "", e) {
			t.Errorf("%s: taken as a plugin call", name)
		}
	}
	h.owner.Owner = false
	if h.gw.runPluginButton(context.Background(), h.owner, "", ev) {
		t.Error("a connection that is not the owner's ran a plugin button")
	}
}

// The tap arrives as a surface_event, and the home screen is shown before
// any chat is open: a button there runs without a session.
func TestPluginTileButtonWithoutSession(t *testing.T) {
	h := newPluginTileHarnessWith(t, notesPlugin, []string{"today"}, nil)
	h.owner.Owner = true
	if h.owner.SessionKey() != "" {
		t.Fatal("the test client has a session")
	}
	h.gw.handleSurfaceEvent(context.Background(), h.owner,
		&protocol.SurfaceEvent{ActionID: "clear", WidgetID: acmeToday, RequestID: "r2"})
	ack := waitFrameOf(t, h.owner, string(protocol.TypeSurfaceAck))
	if ok, _ := ack["ok"].(bool); !ok || ack["request_id"] != "r2" {
		t.Fatalf("ack = %v", ack)
	}
}

// The tool policy judges a button like a swipe.
func TestPluginTileButtonPolicy(t *testing.T) {
	h := newPluginTileHarnessWith(t, notesPlugin, []string{"today"}, map[string]string{"plugin.acme.clear": "deny"})
	h.owner.Owner = true
	if !h.gw.runPluginButton(context.Background(), h.owner, "", &protocol.SurfaceEvent{ActionID: "clear", WidgetID: acmeToday, RequestID: "act_1"}) {
		t.Fatal("the button was not taken as a plugin call")
	}
	res := waitFrameOf(t, h.owner, string(protocol.TypeErrorResponse))
	if res["code"] != "plugin_refused" || res["request_id"] != "act_1" || res["widget_id"] != acmeToday {
		t.Fatalf("refusal = %v", res)
	}
	if h.calls() != "" {
		t.Fatalf("a refused button reached the plugin: %s", h.calls())
	}
}

// An entry's page is made when it is missing and its new tiles start on
// it, in the entry's order; a tile the owner moved stays where it is.
func TestPluginTilesPage(t *testing.T) {
	h := newPluginTileHarnessWith(t, notesPlugin, []string{"today"}, nil)
	// The tile was drawn before the entry named a page: on the first page.
	if w, _ := h.hub.HomeWidget(acmeToday); w.Page != "" {
		t.Fatalf("a tile with no page set is on %q", w.Page)
	}
	h.gw.plugins[0].Entry.Page = "Journal"
	h.gw.placePluginTiles()
	pages, _ := h.hub.HomePages()
	if len(pages) != 2 || pages[1].Name != "Journal" {
		t.Fatalf("pages = %+v", pages)
	}
	w, _ := h.hub.HomeWidget(acmeToday)
	if w.Page != pages[1].ID || w.Order != 1 {
		t.Fatalf("the tile is on page %q at %d", w.Page, w.Order)
	}

	// The owner moves it back; the page exists now, so it stays.
	if _, err := h.hub.PlaceHome(surface.Placement{ID: acmeToday, Page: pages[0].ID, ByUser: true}); err != nil {
		t.Fatal(err)
	}
	h.gw.placePluginTiles()
	h.writeTasks("t9 Changed\n")
	h.draw()
	if w, _ := h.hub.HomeWidget(acmeToday); w.Page == pages[1].ID {
		t.Fatal("a tile the owner moved was put back on the plugin's page")
	}
	if pages, _ := h.hub.HomePages(); len(pages) != 2 {
		t.Fatalf("the page was made twice: %+v", pages)
	}

	// A tile drawn for the first time starts on the page.
	if _, err := h.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetRemove, WidgetID: acmeToday, PluginDraw: "acme"}); err != nil {
		t.Fatal(err)
	}
	h.writeTasks("t1 Water plants\n")
	h.draw()
	if w, ok := h.hub.HomeWidget(acmeToday); !ok || w.Page != pages[1].ID || w.Order != 1 {
		t.Fatalf("a new tile is on page %q at %d (there: %v)", w.Page, w.Order, ok)
	}
}

// A list client that did not declare surface.list.v2 is sent a journal's
// list in a form it can draw; one that did is sent it as stored.
func TestJournalListForOlderClients(t *testing.T) {
	h := newPluginTileHarnessWith(t, journalPlugin, []string{"today"}, nil)
	h.writeTasks("t1 bujo-done Water plants\n")
	h.draw()
	icon := func(c *Client) interface{} {
		for len(c.Send) > 0 {
			<-c.Send
		}
		h.gw.sendHomeSnapshot(c)
		raw := rawFrame(t, c)
		var msg struct {
			Widgets []struct {
				ID   string
				Root struct {
					Trailing []string
					Items    []struct{ Icon string }
				}
			}
		}
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Fatal(err)
		}
		for _, w := range msg.Widgets {
			if w.ID == acmeToday {
				return w.Root.Items[0].Icon + "/" + strings.Join(w.Root.Trailing, ",")
			}
		}
		t.Fatalf("no plugin tile in %s", raw)
		return nil
	}
	if got := icon(h.owner); got != "check/" {
		t.Fatalf("an older client was sent %v", got)
	}
	h.owner.setJournalCapable(true)
	if got := icon(h.owner); got != "bujo-done/later" {
		t.Fatalf("a journal client was sent %v", got)
	}
}

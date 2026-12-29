package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// A plugin whose tile has a header detail, a row with a thumbnail-less
// value column and two buttons that open the sheet `room`.
const richPlugin = `#!/bin/sh
case "$2" in
manifest) cat <<'JSON'
{"protocol":1,"name":"acme","version":"0.1","description":"Acme rooms.","guide":"",
 "tools":[{"name":"noop","description":"Nothing.","input_schema":{"type":"object"},"effect":"read"}],
 "views":[{"name":"today","title":"Rooms","description":"Rooms."},
          {"name":"room","title":"Room","description":"One room.","sheet":true}]}
JSON
;;
view)
  req=$(cat)
  case "$3" in
  room) printf '{"ok":true,"title":"Room","detail":"sheet","root":{"type":"text","value":%s}}\n' "$(printf '%s' "$req" | sed -n 's/.*"mode":\("[a-z]*"\).*/\1/p')";;
  *) cat <<'JSON'
{"ok":true,"detail":"  2 rooms  ","column":2,"root":{"type":"stack","children":[
 {"type":"text","value":"KITCHEN","style":"chip"},
 {"type":"stack","axis":"h","children":[
  {"type":"action","action_id":"move","label":"Move","sheet":{"view":"room","args":{"mode":"move"}}},
  {"type":"action","action_id":"group","label":"Group","sheet":{"view":"room","args":{"mode":"group"}}}]},
 {"type":"list","id":"rows","items":[{"id":"a","title":"Oatmeal","lead":"7:30","value":"420 kcal","value_detail":"18 g P"}]}]}}
JSON
  ;;
  esac
;;
*) exit 2;;
esac
`

func newRichHarness(t *testing.T) *pluginTileHarness {
	t.Helper()
	h := newPluginTileHarnessWith(t, richPlugin, []string{"today"}, nil)
	h.owner.Owner = true
	h.owner.setJournalCapable(true)
	h.owner.setSheetCapable(true)
	h.owner.setMediaNodesCapable(true)
	h.owner.setRichCapable(true)
	return h
}

// homeTile is the tile id as c is sent it in a home snapshot.
func (h *pluginTileHarness) homeTile(c *Client, id string) map[string]interface{} {
	h.t.Helper()
	drain(c)
	h.gw.sendHomeSnapshot(c)
	snap := waitFrame(h.t, c)
	widgets, _ := snap["widgets"].([]interface{})
	for _, raw := range widgets {
		if w, _ := raw.(map[string]interface{}); w["id"] == id {
			return w
		}
	}
	h.t.Fatalf("no tile %s in %v", id, snap)
	return nil
}

// A view's `detail` is kept on the tile, cleaned, and reaches the clients
// that declared surface.rich.v1 with the rest of the additions as stored.
// The others are sent the tile without it, the buttons as rows.
func TestPluginTileDetailAndRichForms(t *testing.T) {
	h := newRichHarness(t)
	w, ok := h.hub.HomeWidget(acmeToday)
	if !ok || w.Detail != "2 rooms" || w.Column != 2 || w.Title != "Rooms" {
		t.Fatalf("stored tile = %+v", w)
	}
	if err := h.gw.putPluginTile(&h.gw.pluginTiles, h.gw.pluginTiles.tiles[0], w.Title, pluginHead{detail: "3 rooms", column: 2}, w.Root, 0); err != nil {
		t.Fatal(err)
	}
	if w, _ = h.hub.HomeWidget(acmeToday); w.Detail != "3 rooms" {
		t.Fatalf("a changed detail alone did not rewrite the tile: %q", w.Detail)
	}
	h.draw()
	if w, _ = h.hub.HomeWidget(acmeToday); w.Detail != "2 rooms" {
		t.Fatalf("after a draw the detail is %q", w.Detail)
	}

	tile := h.homeTile(h.owner, acmeToday)
	raw, _ := json.Marshal(tile)
	for _, want := range []string{`"detail":"2 rooms"`, `"column":2`, `"style":"chip"`, `"sheet":{"args":{"mode":"move"},"view":"room"}`, `"type":"action"`, `"lead":"7:30"`, `"value_detail":"18 g P"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("a rich client's tile lacks %s: %s", want, raw)
		}
	}

	older := h.listClient("older")
	older.Owner = true
	older.setJournalCapable(true)
	older.setSheetCapable(true)
	raw, _ = json.Marshal(h.homeTile(older, acmeToday))
	for _, gone := range []string{`"detail"`, `"column"`, "chip", `"type":"action"`, `"lead"`, `"value_detail"`} {
		if strings.Contains(string(raw), gone) {
			t.Errorf("an older client's tile has %s: %s", gone, raw)
		}
	}
	for _, want := range []string{`"id":"sheets.move"`, `"id":"group"`, `"meta":"420 kcal · 18 g P"`, `"subtitle":"7:30"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("an older client's tile lacks %s: %s", want, raw)
		}
	}

	// The button's sheet, by its action id.
	open := func(c *Client, msg protocol.SurfaceSheetOpen) map[string]interface{} {
		t.Helper()
		drain(c)
		msg.Scope, msg.WidgetID = "home", acmeToday
		h.gw.handleSurfaceSheetOpen(context.Background(), c, &msg)
		return nextOfType(t, c, string(protocol.TypeSurfaceSheet))
	}
	res := open(h.owner, protocol.SurfaceSheetOpen{ActionID: "group", RequestID: "o1"})
	sheet, _ := res["sheet_id"].(string)
	if ok, _ := res["ok"].(bool); !ok || sheet != surface.PluginSheetID("acme", "room", map[string]interface{}{"mode": "group"}) {
		t.Fatalf("open by button = %v", res)
	}
	raw, _ = json.Marshal(res["widget"])
	if !strings.Contains(string(raw), `"value":"group"`) || !strings.Contains(string(raw), `"detail":"sheet"`) {
		t.Fatalf("the sheet = %s", raw)
	}
	// The row an older client was sent opens the same sheet, without the
	// detail.
	res = open(older, protocol.SurfaceSheetOpen{NodeID: "sheets.move", ItemID: "group", RequestID: "o2"})
	if ok, _ := res["ok"].(bool); !ok || res["sheet_id"] != sheet {
		t.Fatalf("open by legacy row = %v", res)
	}
	if raw, _ = json.Marshal(res["widget"]); strings.Contains(string(raw), `"detail"`) {
		t.Fatalf("an older client's sheet = %s", raw)
	}
	// Refused: a button that is not there, a row of a real list that
	// opens nothing, a frame that names both.
	for _, msg := range []protocol.SurfaceSheetOpen{
		{ActionID: "nope", RequestID: "o3"},
		{NodeID: "rows", ItemID: "group", RequestID: "o4"},
	} {
		if res := open(h.owner, msg); res["code"] != protocol.ItemCodeNoSheet {
			t.Errorf("%+v = %v", msg, res)
		}
	}
	if res := open(h.owner, protocol.SurfaceSheetOpen{ActionID: "group", NodeID: "rows", ItemID: "a", RequestID: "o5"}); res["code"] != protocol.ItemCodeInvalid {
		t.Errorf("both a button and a row = %v", res)
	}
}

// A tile's detail is saved with it.
func TestHomeStoreKeepsDetail(t *testing.T) {
	db := openHomeDB(t)
	store := homeStore{db: func() *sql.DB { return db }}
	root := surface.Node{"type": "text", "value": "x"}
	in := []*surface.Widget{
		{ID: "plugin.acme.now", Title: "Now", Detail: "2 rooms", Column: 3, Root: root},
		{ID: "plain", Title: "Plain", Root: root},
	}
	if err := store.SaveHome(in); err != nil {
		t.Fatal(err)
	}
	out, err := store.LoadHome()
	if err != nil || len(out) != 2 {
		t.Fatalf("load: %v %v", out, err)
	}
	got := map[string]string{}
	for _, w := range out {
		got[w.ID] = fmt.Sprintf("%s/%d", w.Detail, w.Column)
	}
	if got["plugin.acme.now"] != "2 rooms/3" || got["plain"] != "/0" {
		t.Errorf("details = %v", got)
	}
}

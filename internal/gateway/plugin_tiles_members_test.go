package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/database"
	"conduit/internal/members"
	"conduit/internal/plugins"
	"conduit/internal/policy"
	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// "kit" keeps lines "<id> <title>" in its private directory, one directory
// per person, and appends every call it gets to `calls` there. Its board
// has one of everything a person can touch.
const kitPlugin = `#!/bin/sh
D="$CONDUIT_PLUGIN_DATA"
case "$2" in
manifest) cat <<'JSON'
{"protocol":1,"name":"kit","version":"0.1","description":"Kit.","guide":"",
 "tools":[{"name":"done","description":"Done.","input_schema":{"type":"object"},"effect":"write","changes":["board"]},
          {"name":"add","description":"Add.","input_schema":{"type":"object"},"effect":"write","changes":["board"]},
          {"name":"level","description":"Level.","input_schema":{"type":"object"},"effect":"write","changes":["board"]},
          {"name":"fail","description":"Fail.","input_schema":{"type":"object"},"effect":"write"}],
 "views":[{"name":"board","title":"Board","description":"All."},{"name":"note","title":"Note","description":"Text."},
          {"name":"row","title":"Row","description":"One.","sheet":true}]}
JSON
;;
view)
  req=$(cat)
  if [ -f "$D/broken" ]; then echo "{\"ok\":false,\"error\":\"cannot read $D/lines\"}"; exit 0; fi
  if [ -f "$D/crash" ]; then echo "private words" >&2; exit 3; fi
  first=$(head -1 "$D/lines" 2>/dev/null)
  case "$3" in
  note) printf '{"ok":true,"root":{"type":"text","value":"note of %s"}}\n' "$first"; exit 0;;
  row) printf '{"ok":true,"root":{"type":"stack","children":[{"type":"text","value":"sheet of %s"},{"type":"action","action_id":"sheetdone","label":"Done","plugin":{"tool":"add","args":{"line":"from-sheet"}}}]}}\n' "$first"; exit 0;;
  esac
  printf '{"ok":true,"title":"Kit","span":2,"root":{"type":"stack","children":['
  printf '{"type":"action","action_id":"tap","label":"Tap","plugin":{"tool":"add","args":{"line":"tapped"}}},'
  printf '{"type":"action","action_id":"bad","label":"Bad","plugin":{"tool":"fail","args":{}}},'
  printf '{"type":"action","action_id":"form","label":"Form","plugin":{"tool":"add","args":{"line":"{{form.what}}"}},"form":{"fields":[{"name":"what","label":"What","kind":"text"}]}},'
  printf '{"type":"entity","entity":"lock.front"},'
  printf '{"type":"slider","id":"vol","label":"Vol","value":%s,"min":0,"max":50,"step":5,"plugin":{"tool":"level","args":{"level":"{{input.value}}"}}},' "$(cat "$D/level" 2>/dev/null || echo 10)"
  printf '{"type":"list","id":"rows","compose":{"placeholder":"Add","plugin":{"tool":"add","args":{"line":"{{input.text}}"}}},"actions":[{"id":"done","label":"Done","effect":"remove","plugin":{"tool":"done","args":{"id":"{{item.ref}}"}}},{"id":"hide","label":"Hide","effect":"remove","local":true}],"trailing":["done","hide"],"items":['
  sep=""
  while read id title; do printf '%s{"id":"%s","title":"%s","ref":"%s","sheet":{"view":"row","args":{"id":"%s"}}}' "$sep" "$id" "$title" "$id" "$id"; sep=","; done < "$D/lines"
  printf ']}]}}\n'
;;
call)
  req=$(cat); echo "$req" >> "$D/calls"
  case "$3" in
  done) id=$(printf '%s' "$req" | sed -n 's/.*"id":"\([a-z0-9]*\)".*/\1/p'); grep -v "^$id " "$D/lines" > "$D/new"; mv "$D/new" "$D/lines"; echo '{"ok":true,"changed":["board"]}';;
  add) l=$(printf '%s' "$req" | sed 's/.*"line":"\([^"]*\)".*/\1/'); echo "n$(date +%s%N | tail -c 6)$$ $l" >> "$D/lines"; echo '{"ok":true,"changed":["board"]}';;
  level) printf '%s' "$req" | sed 's/.*"level":\([0-9]*\).*/\1/' > "$D/level"; echo '{"ok":true,"changed":["board"]}';;
  fail) echo "{\"ok\":false,\"error\":\"no room in $D\"}";;
  esac;;
*) exit 2;;
esac
`

const kitBoard, kitNote = "plugin.kit.board", "plugin.kit.note"

// memberTileHarness is the owner, alice and bob on the same plugin, each
// with a connection that shows their home screen.
type memberTileHarness struct {
	*listHarness
	root string
	c    map[string]*Client
}

func newMemberTileHarness(t *testing.T, change ...func(*config.PluginEntry)) *memberTileHarness {
	t.Helper()
	h := &memberTileHarness{listHarness: newListHarness(t), c: map[string]*Client{}}
	h.gw.setLifecycleCtx(context.Background())
	h.root = enableTestMembers(t, h.gw, "m_alice", "m_bob", "m_carol")
	h.gw.initMemberHome(h.hub)
	wireMemberHome(h.pagesHarness)
	path := filepath.Join(t.TempDir(), "kit")
	if err := os.WriteFile(path, []byte(kitPlugin), 0o700); err != nil {
		t.Fatal(err)
	}
	e := config.PluginEntry{Name: "kit", Path: path, PrivateData: true, Members: "own", Tiles: []string{"board", "note"}}
	for _, c := range change {
		c(&e)
	}
	cfg := config.PluginsConfig{Entries: []config.PluginEntry{e}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	h.gw.plugins = plugins.Load(context.Background(), cfg, h.root, newTestLogger())
	if !h.gw.plugins[0].Loaded() {
		t.Fatal(h.gw.plugins[0].Err)
	}
	h.gw.memberPlugins = newMemberPlugins(h.gw)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		h.gw.stopMemberTiles(ctx)
		h.gw.memberPlugins.close(ctx)
	})
	h.gw.initPluginTiles()
	h.c["owner"] = h.listClient("conn-owner")
	h.capable(h.c["owner"])
	h.write("owner", "lines", "r1 owner-line\n")
	for _, id := range []string{"m_alice", "m_bob"} {
		h.edit(func(f *members.File) {
			if err := f.SetPlugins(id, []string{"kit"}); err != nil {
				t.Fatal(err)
			}
		})
		setMemberHome(t, h.root, id, true, nil)
		h.write(id, "lines", "r1 "+strings.TrimPrefix(id, "m_")+"-line\n")
		h.join(id, "conn-"+id)
	}
	h.gw.pluginTiles.markAll()
	h.gw.drawDirtyPluginTiles(context.Background())
	for id := range h.c {
		h.settle(id)
	}
	return h
}

func (h *memberTileHarness) capable(c *Client) {
	c.setListCapable(true)
	c.setJournalCapable(true)
	c.setSheetCapable(true)
	c.setMediaNodesCapable(true)
	c.setFlapCapable(true)
	c.setRichCapable(true)
}

func (h *memberTileHarness) join(id, conn string) *Client {
	h.t.Helper()
	c := memberHomeClient(h.gw, conn, id, true)
	h.capable(c)
	h.c[id] = c
	h.gw.syncMemberTiles()
	return c
}

func (h *memberTileHarness) edit(f func(*members.File)) { h.t.Helper(); wireEdit(h.t, h.root, f) }

func (h *memberTileHarness) dir(who string) string {
	if who == "owner" {
		return filepath.Join(h.root, "plugin-data", "kit")
	}
	return filepath.Join(h.root, "members", who, "plugin-data", "kit")
}

func (h *memberTileHarness) write(who, file, body string) {
	h.t.Helper()
	if err := os.MkdirAll(h.dir(who), 0o700); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.dir(who), file), []byte(body), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *memberTileHarness) read(who, file string) string {
	raw, _ := os.ReadFile(filepath.Join(h.dir(who), file))
	return string(raw)
}

// tile is a tile as the hub holds it for who, as JSON.
func (h *memberTileHarness) tile(who, id string) string {
	set := &h.gw.pluginTiles
	if who != "owner" {
		set = h.gw.memberTileSet(who)
	}
	w, ok := h.gw.tileWidget(set, id)
	if !ok {
		return ""
	}
	raw, _ := json.Marshal(w)
	return string(raw)
}

// settle waits until who's board shows their first line.
func (h *memberTileHarness) settle(who string) {
	h.t.Helper()
	want := strings.TrimPrefix(who, "m_") + "-line"
	waitFor(h.t, 5*time.Second, who+"'s tiles", func() bool {
		return strings.Contains(h.tile(who, kitBoard), want) && strings.Contains(h.tile(who, kitNote), want)
	})
}

// home is the last home screen c was sent, "" when none.
func (h *memberTileHarness) home(c *Client) string {
	last := ""
	for _, f := range frames(c) {
		if strings.Contains(f, `"op":"snapshot"`) {
			last = f
		}
	}
	return last
}

func (h *memberTileHarness) answer(c *Client, send func()) map[string]interface{} {
	h.t.Helper()
	drain(c)
	send()
	for i := 0; i < 60; i++ {
		f := waitFrame(h.t, c)
		switch f["type"] {
		case "surface_item_result", "surface_ack", "error_response", "surface_sheet", "surface_refreshed":
			return f
		}
	}
	h.t.Fatal("no answer")
	return nil
}

func (h *memberTileHarness) swipe(c *Client, tile, item, action, op string) map[string]interface{} {
	h.t.Helper()
	return h.answer(c, func() {
		h.gw.handleSurfaceItemAction(c, &protocol.SurfaceItemAction{Scope: "home", WidgetID: tile, NodeID: "rows", ItemID: item, Action: action, OpID: op})
	})
}

func (h *memberTileHarness) press(c *Client, tile, action string, form map[string]string) map[string]interface{} {
	h.t.Helper()
	return h.answer(c, func() {
		h.gw.handleSurfaceEvent(context.Background(), c, &protocol.SurfaceEvent{ActionID: action, WidgetID: tile, RequestID: "p", Form: form})
	})
}

func (h *memberTileHarness) open(c *Client, tile, item string) map[string]interface{} {
	h.t.Helper()
	return h.answer(c, func() {
		h.gw.handleSurfaceSheetOpen(context.Background(), c, &protocol.SurfaceSheetOpen{Scope: "home", WidgetID: tile, NodeID: "rows", ItemID: item, RequestID: "s"})
	})
}

// work runs the queue past the undo window until nothing waits.
func (h *memberTileHarness) work() {
	h.now = h.now.Add(time.Minute)
	for i := 0; i < 5; i++ {
		h.run()
		h.gw.itemActions.members.Wait()
	}
}

var everybody = []string{"owner", "m_alice", "m_bob"}

func (h *memberTileHarness) others(who string) []string {
	return slices.DeleteFunc(slices.Clone(everybody), func(s string) bool { return s == who })
}

// Everything a person can do on their board reaches their own instance, as
// a tap by them, and changes nobody else's records, tiles or screens.
func TestMemberTiles_EachTheirOwn(t *testing.T) {
	h := newMemberTileHarness(t)
	for _, who := range everybody[1:] {
		h.gw.sendMemberHome(h.c[who])
		s := h.home(h.c[who])
		for _, other := range h.others(who) {
			if strings.Contains(s, strings.TrimPrefix(other, "m_")+"-line") {
				t.Errorf("%s is shown %s's tile: %s", who, other, s)
			}
		}
		if !strings.Contains(s, `"id":"plugin.kit.board"`) || strings.Contains(s, who+":") {
			t.Errorf("%s: tile id on the wire: %s", who, s)
		}
		if strings.Contains(s, "lock.front") {
			t.Errorf("%s is shown a device that was not granted: %s", who, s)
		}
	}
	for _, who := range everybody {
		c := h.c[who]
		for _, x := range everybody {
			h.write(x, "calls", "")
			drain(h.c[x])
		}
		lines := map[string]string{}
		for _, o := range h.others(who) {
			lines[o] = h.read(o, "lines")
		}
		if r := h.press(c, kitBoard, "tap", nil); r["type"] != "surface_ack" {
			t.Fatalf("%s button: %v", who, r)
		}
		if r := h.press(c, kitBoard, "form", map[string]string{"what": "formed"}); r["type"] != "surface_ack" {
			t.Fatalf("%s form: %v", who, r)
		}
		v := 25.0
		if r := h.answer(c, func() {
			h.gw.handleSurfaceSlider(context.Background(), c, &protocol.SurfaceSlider{Scope: "home", WidgetID: kitBoard, NodeID: "vol", Value: &v, RequestID: "v"})
		}); r["type"] != "surface_ack" {
			t.Fatalf("%s slider: %v", who, r)
		}
		wantResult(t, h.answer(c, func() {
			h.gw.handleSurfaceCompose(c, &protocol.SurfaceCompose{Scope: "home", WidgetID: kitBoard, NodeID: "rows", Text: "composed", OpID: h.opID()})
		}), true, "queued", "")
		wantResult(t, h.swipe(c, kitBoard, "r1", "done", h.opID()), true, "queued", "")
		sheet := h.open(c, kitBoard, "r1")
		if sheet["ok"] != true || !strings.Contains(fmt.Sprint(sheet["widget"]), "sheet of r1 "+strings.TrimPrefix(who, "m_")) {
			t.Fatalf("%s sheet: %v", who, sheet)
		}
		if r := h.press(c, sheet["sheet_id"].(string), "sheetdone", nil); r["type"] != "surface_ack" {
			t.Fatalf("%s button on a sheet: %v", who, r)
		}
		h.work()

		calls := strings.Split(strings.TrimSpace(h.read(who, "calls")), "\n")
		if len(calls) != 6 {
			t.Fatalf("%s: %d calls: %q", who, len(calls), calls)
		}
		for _, l := range calls {
			if !strings.Contains(l, `"origin":"tap","principal":"`+who+`"`) || !strings.Contains(l, `"root_origin":"tap"`) {
				t.Errorf("%s: %s", who, l)
			}
		}
		if s := h.read(who, "lines"); strings.Contains(s, "r1 ") || !strings.Contains(s, "composed") || !strings.Contains(s, "formed") || !strings.Contains(s, "from-sheet") {
			t.Errorf("%s has %q", who, s)
		}
		waitFor(t, 5*time.Second, who+"'s board to follow", func() bool {
			return strings.Contains(h.tile(who, kitBoard), "composed") && !strings.Contains(h.tile(who, kitBoard), `"r1"`)
		})
		for _, o := range h.others(who) {
			if got := h.read(o, "calls"); got != "" {
				t.Errorf("%s's taps reached %s: %s", who, o, got)
			}
			if h.read(o, "lines") != lines[o] {
				t.Errorf("%s's taps changed %s's records", who, o)
			}
			for _, f := range frames(h.c[o]) {
				if strings.Contains(f, "surface") {
					t.Errorf("%s was sent something of %s's: %s", o, who, f)
				}
			}
		}
		h.write(who, "lines", "r1 "+strings.TrimPrefix(who, "m_")+"-line\n")
	}
}

// Requests that name somebody else's tile, row, sheet or action.
func TestMemberTiles_WrongPerson(t *testing.T) {
	h := newMemberTileHarness(t)
	h.write("m_alice", "lines", "r1 alice-line\nonlyalice secret\n")
	h.gw.memberTileSet("m_alice").markAll()
	h.gw.memberTileSet("m_alice").nudge()
	waitFor(t, 5*time.Second, "alice's row", func() bool { return strings.Contains(h.tile("m_alice", kitBoard), "onlyalice") })

	op := h.opID()
	wantResult(t, h.swipe(h.c["m_alice"], kitBoard, "onlyalice", "done", op), true, "queued", "")
	sheet := h.open(h.c["m_alice"], kitBoard, "onlyalice")["sheet_id"].(string)
	for _, who := range []string{"owner", "m_bob"} {
		c := h.c[who]
		// Alice's queue key as a tile id, her row, her op, her sheet.
		if r := h.swipe(c, "m_alice:"+kitBoard, "r1", "done", h.opID()); r["ok"] == true {
			t.Errorf("%s: %v", who, r)
		}
		wantResult(t, h.swipe(c, kitBoard, "onlyalice", "done", h.opID()), false, "", "unknown_item")
		if r := h.swipe(c, kitBoard, "r1", "done", op); r["ok"] == true || r["state"] != nil {
			t.Errorf("%s learns of alice's op: %v", who, r)
		}
		wantResult(t, h.undo(c, op), false, "", "unknown_op")
		if r := h.press(c, sheet, "sheetdone", nil); r["type"] == "surface_ack" {
			t.Errorf("%s pressed a button on alice's sheet", who)
		}
		if r := h.open(c, sheet, "r1"); r["ok"] == true {
			t.Errorf("%s opened from alice's sheet", who)
		}
		h.gw.handleSurfaceSheetClose(c, &protocol.SurfaceSheetClose{SheetID: sheet})
		drain(c)
		h.gw.sendMemberHome(c)
		h.gw.sendHomeSnapshot(c)
		if s := strings.Join(frames(c), ""); strings.Contains(s, "secret") || strings.Contains(s, "onlyalice") || strings.Contains(s, sheet) {
			t.Errorf("%s is sent alice's: %s", who, s)
		}
	}
	if h.tile("m_alice", sheet) == "" {
		t.Error("alice's sheet was closed by somebody else")
	}
	// Alice's own snapshot has her sheet and the row's waiting state.
	drain(h.c["m_alice"])
	h.gw.sendMemberHome(h.c["m_alice"])
	if s := h.home(h.c["m_alice"]); !strings.Contains(s, sheet) || !strings.Contains(s, `"item_states"`) || strings.Contains(s, "m_alice:") {
		t.Errorf("alice's home: %s", s)
	}
	wantResult(t, h.undo(h.c["m_alice"], op), true, "cancelled", "")

	// A member without the plugin, one with home off, an automation token.
	setMemberHome(t, h.root, "m_carol", true, nil)
	carol := memberHomeClient(h.gw, "conn-carol", "m_carol", true)
	h.capable(carol)
	h.gw.syncMemberTiles()
	wantResult(t, h.swipe(carol, kitBoard, "r1", "done", h.opID()), false, "", "unknown_item")
	robot := h.connect("robot", true)
	robot.Owner = false
	robot.setHomeCapable(false)
	h.capable(robot)
	wantResult(t, h.swipe(robot, kitBoard, "r1", "done", h.opID()), false, "", "forbidden")
	h.work()
	for _, who := range everybody {
		if s := h.read(who, "calls"); s != "" {
			t.Errorf("%s: %s", who, s)
		}
	}
	// Refresh draws the asker's own.
	if r := h.answer(h.c["m_bob"], func() {
		h.gw.handleSurfaceRefresh(context.Background(), h.c["m_bob"], &protocol.SurfaceRefresh{Scope: "home", RequestID: "r"})
	}); r["type"] != "surface_refreshed" {
		t.Errorf("refresh: %v", r)
	}
	if strings.Contains(h.tile("m_bob", kitBoard), "alice") {
		t.Error("bob's refresh drew alice's")
	}
}

// Losing the plugin, the home or the account takes the tiles away and
// refuses what waits; another person's stay.
func TestMemberTiles_Taken(t *testing.T) {
	cases := map[string]func(h *memberTileHarness){
		"switched off": func(h *memberTileHarness) {
			h.edit(func(f *members.File) { _ = f.SetPlugins("m_alice", nil) })
		},
		"home off": func(h *memberTileHarness) { setMemberHome(h.t, h.root, "m_alice", false, nil) },
		"disabled": func(h *memberTileHarness) {
			h.edit(func(f *members.File) { _ = f.SetDisabled("m_alice", true, time.Now()) })
		},
		"plugin gone": func(h *memberTileHarness) {
			h.gw.pluginsMu.Lock()
			h.gw.plugins = nil
			h.gw.pluginsMu.Unlock()
		},
	}
	for name, take := range cases {
		t.Run(name, func(t *testing.T) {
			h := newMemberTileHarness(t)
			alice := h.c["m_alice"]
			sheet, _ := h.open(alice, kitBoard, "r1")["sheet_id"].(string)
			wantResult(t, h.swipe(alice, kitBoard, "r1", "done", h.opID()), true, "queued", "")
			drain(alice)
			take(h)
			// At once, before the watcher has looked.
			if r := h.press(alice, kitBoard, "tap", nil); r["type"] == "surface_ack" {
				t.Error("a tap still works")
			}
			h.gw.syncMemberTiles()
			for _, id := range []string{kitBoard, kitNote, sheet} {
				if h.tile("m_alice", id) != "" {
					t.Errorf("%s is still there", id)
				}
			}
			h.gw.sendMemberHome(alice)
			if s := h.home(alice); strings.Contains(s, "plugin.kit") || strings.Contains(s, "alice-line") {
				t.Errorf("home: %s", s)
			}
			h.work()
			if s := h.read("m_alice", "calls"); s != "" {
				t.Errorf("what waited ran: %s", s)
			}
			if name != "plugin gone" {
				if r := h.press(h.c["m_bob"], kitBoard, "tap", nil); r["type"] != "surface_ack" {
					t.Errorf("bob: %v", r)
				}
			}
		})
	}
}

// A swipe made just before the app closed still runs; the loop stops with
// the last connection, and the tiles are there when they come back.
func TestMemberTiles_Disconnect(t *testing.T) {
	h := newMemberTileHarness(t)
	alice := h.c["m_alice"]
	sheet := h.open(alice, kitBoard, "r1")["sheet_id"].(string)
	wantResult(t, h.swipe(alice, kitBoard, "r1", "done", h.opID()), true, "queued", "")
	h.gw.ws.ClientMu.Lock()
	delete(h.gw.ws.Clients, alice.ID)
	h.gw.ws.ClientMu.Unlock()
	h.gw.releaseClientSheets(alice)
	h.gw.syncMemberTiles()
	ts := h.gw.memberTileSet("m_alice")
	ts.mu.Lock()
	running := ts.cancel != nil
	ts.mu.Unlock()
	if running || h.tile("m_alice", sheet) != "" || h.tile("m_alice", kitBoard) == "" {
		t.Fatalf("running %v, sheet %q", running, h.tile("m_alice", sheet))
	}
	h.work()
	if !strings.Contains(h.read("m_alice", "calls"), `"id":"r1"`) {
		t.Fatal("the swipe was lost")
	}
	h.write("m_alice", "lines", "r9 back-again\n")
	h.join("m_alice", "conn-2")
	waitFor(t, 5*time.Second, "a fresh drawing", func() bool { return strings.Contains(h.tile("m_alice", kitBoard), "back-again") })
}

// The agent's tools and the owner's own paths do not reach a member's
// plugin tiles, and a closed one stays closed until its content changes.
func TestMemberTiles_OnlyTheGatewayWrites(t *testing.T) {
	h := newMemberTileHarness(t)
	node := surface.Node{"type": "text", "value": "forged"}
	for _, op := range []*surface.Op{
		{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: kitBoard, Root: node}},
		{Op: surface.OpWidgetRemove, WidgetID: kitBoard},
		{Op: surface.OpWidgetPut, PluginDraw: "kit", Widget: &surface.Widget{ID: kitBoard, Root: node}},
	} {
		_, _ = h.hub.ApplyMemberHome("m_alice", op)
		if s := h.tile("m_alice", kitBoard); !strings.Contains(s, "alice-line") {
			t.Fatalf("%s: %s", op.Op, s)
		}
	}
	var rows int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM surface_home_widgets WHERE principal = 'm_alice'`).Scan(&rows); err != nil || rows != 0 {
		t.Errorf("%d rows saved, %v", rows, err)
	}
	h.gw.handleMemberDismiss(h.c["m_alice"], &protocol.SurfaceDismiss{WidgetID: kitNote})
	ts := h.gw.memberTileSet("m_alice")
	h.gw.redrawPluginTiles(context.Background(), pluginRedrawScope{who: "m_alice"})
	ts.markAll()
	h.gw.drawDirtyTiles(context.Background(), ts, func(pluginTile) bool { return true })
	h.gw.sendMemberHome(h.c["m_alice"])
	if s := h.home(h.c["m_alice"]); strings.Contains(s, kitNote) || !strings.Contains(s, kitBoard) {
		t.Errorf("closed tile: %s", s)
	}
	if !strings.Contains(h.tile("m_bob", kitNote), "bob-line") || h.tile("owner", kitNote) == "" {
		t.Error("closing alice's closed another's")
	}
	h.write("m_alice", "lines", "r1 alice-changed\n")
	ts.markAll()
	h.gw.drawDirtyTiles(context.Background(), ts, func(pluginTile) bool { return true })
	h.gw.sendMemberHome(h.c["m_alice"])
	if s := h.home(h.c["m_alice"]); !strings.Contains(s, "note of r1 alice-changed") {
		t.Errorf("changed tile stays closed: %s", s)
	}
}

// Policy, member_tools, and what a member reads when something fails.
func TestMemberTiles_PolicyAndErrors(t *testing.T) {
	h := newMemberTileHarness(t)
	alice := h.c["m_alice"]
	r := h.press(alice, kitBoard, "bad", nil)
	if s := fmt.Sprint(r); r["type"] == "surface_ack" || !strings.Contains(s, "no room in") || strings.Contains(s, h.root) {
		t.Errorf("a failure: %v", r)
	}
	ts := h.gw.memberTileSet("m_alice")
	redraw := func() string {
		ts.markAll()
		h.gw.drawDirtyTiles(context.Background(), ts, func(pluginTile) bool { return true })
		return h.tile("m_alice", kitBoard)
	}
	h.write("m_alice", "broken", "")
	if s := redraw(); !strings.Contains(s, "cannot read") || strings.Contains(s, h.root) {
		t.Errorf("the plugin's words: %s", s)
	}
	_ = os.Remove(filepath.Join(h.dir("m_alice"), "broken"))
	h.write("m_alice", "crash", "")
	if s := redraw(); !strings.Contains(s, "could not be shown") || strings.Contains(s, "private words") || strings.Contains(s, "kit:") {
		t.Errorf("a crash: %s", s)
	}
	_ = os.Remove(filepath.Join(h.dir("m_alice"), "crash"))
	redraw()

	h.gw.actionMQTT.audit = policy.New(config.ToolPolicyConfig{Classes: map[string]string{"plugin.kit.add": "deny"}}.Resolve(nil), h.audit)
	if r := h.press(alice, kitBoard, "tap", nil); r["type"] == "surface_ack" {
		t.Error("the policy says no")
	}
	if h.read("m_alice", "lines") != "r1 alice-line\n" {
		t.Error("the call was made")
	}

	n := newMemberTileHarnessNarrow(t)
	if s := n.tile("m_alice", kitBoard); !strings.Contains(s, "could not be shown") {
		t.Errorf("a board that calls tools member_tools leaves out: %s", s)
	}
	if s := n.tile("owner", kitBoard); !strings.Contains(s, "owner-line") {
		t.Errorf("the owner's: %s", s)
	}
}

// newMemberTileHarnessNarrow has a member_tools list without most tools.
func newMemberTileHarnessNarrow(t *testing.T) *memberTileHarness {
	h := newMemberTileHarness(t)
	e := h.gw.plugins[0].Entry
	e.MemberTools = []string{"done"}
	ps := plugins.Load(context.Background(), config.PluginsConfig{Entries: []config.PluginEntry{e}}, h.root, newTestLogger())
	h.gw.pluginsMu.Lock()
	h.gw.plugins = ps
	h.gw.pluginsMu.Unlock()
	h.gw.memberPlugins.noteChange()
	h.gw.syncMemberTiles()
	waitFor(t, 5*time.Second, "the narrowed board", func() bool { return !strings.Contains(h.tile("m_alice", kitBoard), "alice-line") })
	return h
}

// An older gateway on this database must not run a member's entry on the
// owner's plugin: it does not know the tier. Purging a member and deleting
// a plugin's records take what they typed out of the queue.
func TestMemberTiles_QueueRows(t *testing.T) {
	h := newMemberTileHarness(t)
	for _, who := range everybody {
		wantResult(t, h.answer(h.c[who], func() {
			h.gw.handleSurfaceCompose(h.c[who], &protocol.SurfaceCompose{Scope: "home", WidgetID: kitBoard, NodeID: "rows", Text: "typed", OpID: h.opID()})
		}), true, "queued", "")
	}
	tiers := map[string]string{}
	rows, err := h.db.Query(`SELECT widget_id, tier FROM surface_item_actions`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var w, tier string
		_ = rows.Scan(&w, &tier)
		tiers[w] = tier
	}
	rows.Close()
	if tiers[kitBoard] != "plugin" || tiers["m_alice:"+kitBoard] != "member_plugin" || tiers["m_bob:"+kitBoard] != "member_plugin" {
		t.Fatalf("%v", tiers)
	}
	if _, err := h.gw.memberPlugins.deleteData(context.Background(), "m_alice", "kit"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := database.PurgePrincipalHome(context.Background(), h.db, "m_bob"); err != nil {
		t.Fatal(err)
	}
	var left string
	if err := h.db.QueryRow(`SELECT group_concat(widget_id) FROM surface_item_actions`).Scan(&left); err != nil || left != kitBoard {
		t.Errorf("left %q, %v", left, err)
	}
}

// A member's own list tile takes the gateway's local effects, and nothing
// that is the owner's.
func TestMemberTiles_OwnList(t *testing.T) {
	h := newMemberTileHarness(t)
	var root surface.Node
	if err := json.Unmarshal([]byte(`{"type":"list","id":"rows","actions":[{"id":"hide","label":"Hide","effect":"remove","local":true},{"id":"ask","label":"Ask","agent":true,"effect":"remove"}],"trailing":["hide","ask"],"items":[{"id":"r1","title":"one"},{"id":"r2","title":"two"}]}`), &root); err != nil {
		t.Fatal(err)
	}
	if _, err := h.hub.ApplyMemberHome("m_alice", &surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "mine", Title: "Mine", Root: root}}); err != nil {
		t.Fatal(err)
	}
	alice := h.c["m_alice"]
	wantResult(t, h.swipe(alice, "mine", "r2", "ask", h.opID()), false, "", "not_allowed")
	wantResult(t, h.swipe(alice, "mine", "r1", "hide", h.opID()), true, "queued", "")
	wantResult(t, h.swipe(h.c["m_bob"], "mine", "r1", "hide", h.opID()), false, "", "unknown_item")
	h.work()
	w, _ := h.hub.MemberHomeWidget("m_alice", "mine")
	if raw, _ := json.Marshal(w.Root); strings.Contains(string(raw), `"r1"`) || !strings.Contains(string(raw), `"r2"`) {
		t.Errorf("%s", raw)
	}
}

// gateway_info offers rows, sheets and refresh to a member who has tiles.
func TestMemberTiles_Offered(t *testing.T) {
	h := newMemberTileHarness(t)
	has := func(who string) bool {
		return slices.Contains(h.gw.gatewayInfo(h.c[who]).Supports, protocol.CapabilitySurfaceSheetV1)
	}
	if !has("m_alice") || !has("m_bob") {
		t.Fatal("not offered")
	}
	h.edit(func(f *members.File) { _ = f.SetPlugins("m_alice", nil) })
	if has("m_alice") || !has("m_bob") {
		t.Error("offered without tiles")
	}
}

// member_tiles picks which of the tiles a member's own instance shows.
func TestMemberTiles_Picked(t *testing.T) {
	h := newMemberTileHarness(t)
	p := h.gw.pluginList()[0]
	views := func() string {
		var out []string
		tiles, _ := h.gw.memberTilesFor("m_alice")
		for _, tl := range tiles {
			out = append(out, tl.view)
		}
		return strings.Join(out, ",")
	}
	if got := views(); got != "board,note" {
		t.Fatalf("all: %s", got)
	}
	p.Entry.MemberTiles = []string{"note"}
	if got := views(); got != "note" {
		t.Errorf("picked: %s", got)
	}
	e := p.Entry
	for want, change := range map[string]func(*config.PluginEntry){
		"not listed in tiles": func(e *config.PluginEntry) { e.MemberTiles = []string{"other"} },
		"listed twice":        func(e *config.PluginEntry) { e.MemberTiles = []string{"note", "note"} },
		`members "own"`:       func(e *config.PluginEntry) { e.Members = "" },
	} {
		bad := e
		change(&bad)
		cfg := config.PluginsConfig{Entries: []config.PluginEntry{bad}}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
}

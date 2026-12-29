package gateway

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/hoststat"
	"conduit/internal/plugins"
	"conduit/internal/policy"
	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// A task plugin as a shell script: tasks are lines "<id> <title>" in
// $ACME_DIR/tasks; `complete` removes one and reports the view changed;
// every call request is appended to $ACME_DIR/calls.
const taskPlugin = `#!/bin/sh
D="$ACME_DIR"
case "$2" in
manifest) cat <<'JSON'
{"protocol":1,"name":"acme","version":"0.1","description":"Acme tasks.","guide":"Use acme_*.",
 "tools":[{"name":"complete","description":"Complete a task.","input_schema":{"type":"object"},"effect":"write","changes":["today"]},
          {"name":"list","description":"List.","input_schema":{"type":"object"},"effect":"read"}],
 "views":[{"name":"today","title":"Today","description":"Open tasks."},{"name":"broken","description":"Fails."}]}
JSON
;;
view)
  if [ "$3" = broken ]; then echo "view broke" >&2; exit 1; fi
  printf '{"ok":true,"title":"Acme today","span":2,"root":{"type":"list","id":"today","actions":[{"id":"done","label":"Done","effect":"remove","plugin":{"tool":"complete","args":{"id":"{{item.ref}}"}}},{"id":"hide","label":"Hide","effect":"remove","local":true}],"trailing":["done","hide"],"items":['
  sep=""
  while read id title; do printf '%s{"id":"%s","title":"%s","ref":"%s"}' "$sep" "$id" "$title" "$id"; sep=","; done < "$D/tasks"
  printf ']}}\n'
;;
call)
  req=$(cat); echo "$req" >> "$D/calls"
  id=$(printf '%s' "$req" | sed -n 's/.*"id":"\([a-z0-9]*\)".*/\1/p')
  if ! grep -q "^$id " "$D/tasks"; then echo '{"ok":false,"error":"no task '"$id"'"}'; exit 0; fi
  grep -v "^$id " "$D/tasks" > "$D/tasks.new"; mv "$D/tasks.new" "$D/tasks"
  echo '{"ok":true,"content":"Done.","changed":["today"]}'
;;
*) exit 2;;
esac
`

const acmeToday = "plugin.acme.today"

type pluginTileHarness struct {
	*listHarness
	dir   string
	owner *Client
}

// newPluginTileHarness loads the task plugin with tiles and the tool
// policy table classes, and draws its tiles once.
func newPluginTileHarness(t *testing.T, tiles []string, classes map[string]string) *pluginTileHarness {
	t.Helper()
	return newPluginTileHarnessWith(t, taskPlugin, tiles, classes)
}

// newPluginTileHarnessWith is newPluginTileHarness with script as the
// plugin.
func newPluginTileHarnessWith(t *testing.T, script string, tiles []string, classes map[string]string) *pluginTileHarness {
	t.Helper()
	h := &pluginTileHarness{listHarness: newListHarness(t), dir: t.TempDir()}
	path := filepath.Join(h.dir, "acme")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	h.writeTasks("t1 Water plants\nt2 Call Rex\n")
	h.gw.actionMQTT.audit = policy.New(config.ToolPolicyConfig{Classes: classes}.Resolve(nil), h.audit)
	h.gw.plugins = plugins.Load(context.Background(), config.PluginsConfig{Entries: []config.PluginEntry{
		{Name: "acme", Path: path, Env: map[string]string{"ACME_DIR": h.dir}, Tiles: tiles},
	}}, "", nil)
	if !h.gw.plugins[0].Loaded() {
		t.Fatalf("plugin not loaded: %v", h.gw.plugins[0].Err)
	}
	h.gw.initPluginTiles()
	h.draw()
	h.owner = h.listClient("owner")
	return h
}

func (h *pluginTileHarness) writeTasks(s string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.dir, "tasks"), []byte(s), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// draw draws every tile now, as the loop does at start and on its tick.
func (h *pluginTileHarness) draw() {
	h.gw.pluginTiles.markAll()
	h.gw.drawDirtyPluginTiles(context.Background())
}

// titles is the plugin tile's row titles.
func (h *pluginTileHarness) titles() string {
	h.t.Helper()
	w, ok := h.hub.HomeWidget(acmeToday)
	if !ok {
		return "<no tile>"
	}
	items, _ := w.Root["items"].([]interface{})
	var out []string
	for _, raw := range items {
		it, _ := raw.(map[string]interface{})
		out = append(out, it["title"].(string))
	}
	return strings.Join(out, ",")
}

func (h *pluginTileHarness) swipe(item, action string) map[string]interface{} {
	h.t.Helper()
	h.gw.handleSurfaceItemAction(h.owner, &protocol.SurfaceItemAction{
		Scope: "home", WidgetID: acmeToday, NodeID: "today", ItemID: item, Action: action, OpID: h.opID(),
	})
	return nextOfType(h.t, h.owner, string(protocol.TypeSurfaceItemResult))
}

// A plugin tile is drawn from its view; a swipe calls the plugin's tool
// as a tap, with the row's ref; the tool's change redraws the tile.
func TestPluginTileDrawAndSwipe(t *testing.T) {
	h := newPluginTileHarness(t, []string{"today"}, nil)
	w, ok := h.hub.HomeWidget(acmeToday)
	if !ok || w.Title != "Acme today" || h.titles() != "Water plants,Call Rex" {
		t.Fatalf("tile = %+v, rows %q", w, h.titles())
	}
	// A new tile is as wide as its view asks.
	if w.Span != 2 {
		t.Fatalf("span = %d, want the view's 2", w.Span)
	}

	wantResult(t, h.swipe("t1", "done"), true, surface.ItemQueued, "")
	h.now = h.now.Add(time.Minute) // past the undo window
	if n := h.run(); n != 1 {
		t.Fatalf("ran %d entries", n)
	}
	calls, _ := os.ReadFile(filepath.Join(h.dir, "calls"))
	if !strings.Contains(string(calls), `"args":{"id":"t1"}`) || !strings.Contains(string(calls), `"origin":"tap"`) || !strings.Contains(string(calls), `"principal":"owner"`) {
		t.Fatalf("call request = %s", calls)
	}
	// The call reported "today" changed: the next pass redraws it.
	h.gw.drawDirtyPluginTiles(context.Background())
	if h.titles() != "Call Rex" {
		t.Fatalf("after the swipe the tile shows %q", h.titles())
	}
	var tool string
	for _, r := range h.audit.records() {
		if r.Class == "plugin.acme.complete" {
			tool = r.Tool
		}
	}
	if tool != itemActionTool {
		t.Errorf("no policy record for the tap's call: %+v", h.audit.records())
	}

	// A tool failure fails the row with the plugin's reason, once.
	h.writeTasks("t2 Call Rex\n")
	wantResult(t, h.swipe("t2", "done"), true, surface.ItemQueued, "")
	h.writeTasks("") // gone before the call
	h.now = h.now.Add(time.Minute)
	h.run()
	if st := h.gw.itemActions.q.stateOf(itemKey{acmeToday, "today", "t2"}); st.Failed != "done" || st.Reason != "no task t2" {
		t.Fatalf("failed row state = %+v", st)
	}
}

// A redraw that would show the same scene writes nothing, so a tile the
// user closed stays closed until its content changes.
func TestPluginTileDismissStays(t *testing.T) {
	h := newPluginTileHarness(t, []string{"today"}, nil)
	if _, kept, err := h.hub.DismissHome(acmeToday); err != nil || !kept {
		t.Fatalf("dismiss: kept=%v err=%v", kept, err)
	}
	h.draw()
	if w, _ := h.hub.HomeWidget(acmeToday); !w.Dismissed {
		t.Fatal("an unchanged redraw showed the closed tile again")
	}
	h.writeTasks("t3 Renew passport\n")
	h.draw()
	if w, _ := h.hub.HomeWidget(acmeToday); w.Dismissed || h.titles() != "Renew passport" {
		t.Fatalf("a changed redraw: dismissed=%v rows=%q", w.Dismissed, h.titles())
	}
}

// The owner's policy table decides a tap's write: deny refuses the swipe
// at once and queues nothing.
func TestPluginTileSwipeDeniedByPolicy(t *testing.T) {
	h := newPluginTileHarness(t, []string{"today"}, map[string]string{"plugin.acme.complete": "deny"})
	wantResult(t, h.swipe("t1", "done"), false, "", protocol.ItemCodeNotAllowed)
	// "ask" cannot be answered from a tap: refused the same way.
	h2 := newPluginTileHarness(t, []string{"today"}, map[string]string{"plugin.acme": "ask"})
	wantResult(t, h2.swipe("t1", "done"), false, "", protocol.ItemCodeNotAllowed)
	// A local action of the tile still works.
	wantResult(t, h2.swipe("t1", "hide"), true, surface.ItemQueued, "")
}

// A view that fails is drawn as a note saying why, and warns in the
// status check; tiles no entry lists any more are removed at start.
func TestPluginTileErrorsAndStaleTiles(t *testing.T) {
	h := newPluginTileHarness(t, []string{"broken"}, nil)
	w, ok := h.hub.HomeWidget("plugin.acme.broken")
	if !ok || w.Root["type"] != "text" || !strings.Contains(w.Root["value"].(string), "view broke") {
		t.Fatalf("error tile = %+v", w)
	}
	c, _ := h.gw.pluginsCheck()
	if c.State != hoststat.Warn || !strings.Contains(c.Detail, "tiles showing an error: plugin.acme.broken") {
		t.Fatalf("check = %+v", c)
	}

	// The entry now lists "today" only: "broken" goes at the next start.
	h.gw.plugins[0].Entry.Tiles = []string{"today"}
	h.gw.initPluginTiles()
	h.gw.removeStalePluginTiles()
	h.draw()
	if _, ok := h.hub.HomeWidget("plugin.acme.broken"); ok {
		t.Error("the tile no entry lists was kept")
	}
	if h.titles() != "Water plants,Call Rex" {
		t.Errorf("rows = %q", h.titles())
	}
}

// A deny made after the swipe was queued stops the call when it runs, even
// with the policy mode off (the decision is never shadow-only for a tap).
func TestPluginTileSwipeDeniedAtRun(t *testing.T) {
	h := newPluginTileHarness(t, []string{"today"}, nil)
	wantResult(t, h.swipe("t1", "done"), true, surface.ItemQueued, "")
	h.gw.actionMQTT.audit = policy.New(config.ToolPolicyConfig{Mode: policy.ModeOff,
		Classes: map[string]string{"plugin.acme.complete": "deny"}}.Resolve(nil), h.audit)
	h.now = h.now.Add(time.Minute)
	h.run()
	if _, err := os.Stat(filepath.Join(h.dir, "calls")); err == nil {
		t.Fatal("the plugin was called after a deny")
	}
	if st := h.gw.itemActions.q.stateOf(itemKey{acmeToday, "today", "t1"}); st.Failed != "done" {
		t.Fatalf("row state = %+v", st)
	}
}

// An entry with a page keeps the tiles it names in home_tiles on the
// first page.
func TestPluginHomeTilesStayOnTheFirstPage(t *testing.T) {
	h := newPluginTileHarness(t, []string{"today"}, nil)
	h.gw.plugins[0].Entry.Tiles = []string{"today", "broken"}
	h.gw.plugins[0].Entry.Page = "Acme"
	h.gw.plugins[0].Entry.HomeTiles = []string{"today"}
	h.gw.initPluginTiles()
	h.gw.placePluginTiles()
	h.draw()

	pages, err := h.hub.HomePages()
	if err != nil || len(pages) != 2 {
		t.Fatalf("pages: %v %v", pages, err)
	}
	home, ok := h.hub.HomeWidget(acmeToday)
	if !ok || home.Page == pages[1].ID {
		t.Fatalf("the home tile is on page %q", home.Page)
	}
	other, ok := h.hub.HomeWidget("plugin.acme.broken")
	if !ok || other.Page != pages[1].ID || other.Order != 1 {
		t.Fatalf("the other tile is on page %q at %d", other.Page, other.Order)
	}
}

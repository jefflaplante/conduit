package gateway

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"conduit/internal/ai"
	"conduit/internal/config"
	"conduit/internal/plugins"
	"conduit/internal/policy"
	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// The journal tiles end to end with the real bujo binary
// (docs/plugin-bujo.md): the plugin is loaded from its manifest, its
// views are drawn as home tiles, and a client's frames (a compose line, a
// tap, swipes, a button) run its tools on a journal on disk, with no
// model turn.
//
// bujo is not a dependency of this module. The test uses the binary named
// by CONDUIT_TEST_BUJO_BIN, or builds one from the checkout named by
// CONDUIT_TEST_BUJO_SRC (default: ../bujo beside this repository), and is
// skipped when there is neither.

const (
	bujoBinEnv = "CONDUIT_TEST_BUJO_BIN"
	bujoSrcEnv = "CONDUIT_TEST_BUJO_SRC"
)

// bujoViews are the plugin's views in ritual order, all kept as tiles.
// The ninth view, `collection`, is a sheet: never a tile.
var bujoViews = []string{"ritual", "today", "month", "future", "migration", "trackers", "collections", "stale"}

// bujoBinary returns the path of a bujo executable, or skips the test.
func bujoBinary(t *testing.T) string {
	t.Helper()
	if bin := os.Getenv(bujoBinEnv); bin != "" {
		if _, err := os.Stat(bin); err != nil {
			t.Skipf("%s names no bujo binary (%v): skipping the journal end-to-end test", bujoBinEnv, err)
		}
		return bin
	}
	src := os.Getenv(bujoSrcEnv)
	if src == "" {
		src = filepath.Join("..", "..", "..", "bujo")
	}
	src, err := filepath.Abs(src)
	require.NoError(t, err)
	if _, err := os.Stat(filepath.Join(src, "go.mod")); err != nil {
		t.Skipf("no bujo checkout at %s: set %s to one, or %s to a built binary, to run the journal end-to-end test",
			src, bujoSrcEnv, bujoBinEnv)
	}
	bin := filepath.Join(t.TempDir(), "bujo")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Dir = src
	// Its own module, with what is already downloaded: no workspace of
	// the machine, no network.
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod", "GOPROXY=off")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "go build of bujo in %s failed:\n%s", src, out)
	return bin
}

// bujoEntry is the part of a journal entry the test reads.
type bujoEntry struct {
	ID     string `json:"id"`
	Thread string `json:"thread"`
	Scope  string `json:"scope"`
	Month  string `json:"month"`
	Type   string `json:"type"`
	Text   string `json:"text"`
	Status string `json:"status"`
}

// bujoHarness is a gateway whose only plugin is the real bujo, over a
// fresh journal, with a mock provider that must never be called.
type bujoHarness struct {
	*listHarness
	bin, journal string
	owner        *Client
	provider     *ai.MockProvider
}

func bujoTile(view string) string { return surface.PluginTileID("bujo", view) }

// newBujoHarness makes a journal holding the lines in seed, loads bujo
// as the gateway does and draws its tiles. classes is the tool policy
// table over a default of deny.
func newBujoHarness(t *testing.T, bin string, classes map[string]string, seed ...string) *bujoHarness {
	t.Helper()
	h := &bujoHarness{listHarness: newListHarness(t), bin: bin, journal: filepath.Join(t.TempDir(), "journal")}
	h.cli("init")
	// The evening scene, with its button, at any hour of the run.
	h.cli("config", "set", "--evening-from", "00:00")
	for _, line := range seed {
		h.cli("log", "--", line)
	}

	h.provider = ai.NewMockProvider("testprov")
	h.gw.ai.RegisterProvider("testprov", h.provider)
	h.gw.actionMQTT.audit = policy.New(config.ToolPolicyConfig{Default: "deny", Classes: classes}.Resolve(nil), h.audit)
	h.gw.plugins = plugins.Load(context.Background(), config.PluginsConfig{Entries: []config.PluginEntry{
		{Name: "bujo", Path: bin, Env: h.env(), Page: "Journal", Tiles: bujoViews},
	}}, "", nil)
	require.True(t, h.gw.plugins[0].Loaded(), "bujo did not load: %v", h.gw.plugins[0].Err)
	h.gw.initPluginTiles()
	h.gw.placePluginTiles()
	h.gw.pluginTiles.markAll()
	h.gw.drawDirtyPluginTiles(context.Background())

	h.owner = h.listClient("owner")
	h.owner.setJournalCapable(true)
	return h
}

// env points bujo at the test's journal and keeps the machine's git
// settings out of the journal's commits.
func (h *bujoHarness) env() map[string]string {
	return map[string]string{"BUJO_DIR": h.journal, "GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1"}
}

// cli runs the bujo command line on the journal, as its owner would.
func (h *bujoHarness) cli(args ...string) string {
	h.t.Helper()
	cmd := exec.Command(h.bin, args...)
	cmd.Env = os.Environ()
	for k, v := range h.env() {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	require.NoError(h.t, err, "bujo %s:\n%s", strings.Join(args, " "), out)
	return string(out)
}

// entries is a page of the journal as the binary lists it.
func (h *bujoHarness) entries(args ...string) []bujoEntry {
	h.t.Helper()
	var es []bujoEntry
	out := h.cli(append(args, "--json")...)
	require.NoError(h.t, json.Unmarshal([]byte(out), &es), "bujo %v printed %s", args, out)
	return es
}

// entry is the entry with text on the page, which must hold one.
func (h *bujoHarness) entry(text string, page ...string) bujoEntry {
	h.t.Helper()
	var found []bujoEntry
	for _, e := range h.entries(page...) {
		if e.Text == text {
			found = append(found, e)
		}
	}
	require.Len(h.t, found, 1, "entries with text %q on %v", text, page)
	return found[0]
}

// head is the journal's last commit.
func (h *bujoHarness) head() string {
	h.t.Helper()
	cmd := exec.Command("git", "-C", h.journal, "rev-parse", "HEAD")
	out, err := cmd.Output()
	require.NoError(h.t, err)
	return strings.TrimSpace(string(out))
}

// tapEvents counts the journal's changes recorded as made by a tap.
func (h *bujoHarness) tapEvents() int {
	h.t.Helper()
	files, err := filepath.Glob(filepath.Join(h.journal, "events", "*.jsonl"))
	require.NoError(h.t, err)
	n := 0
	for _, f := range files {
		raw, err := os.ReadFile(f)
		require.NoError(h.t, err)
		n += strings.Count(string(raw), `"origin":"tap"`)
	}
	return n
}

// findNode is the first node under n for which match holds.
func findNode(n map[string]interface{}, match func(map[string]interface{}) bool) map[string]interface{} {
	if n == nil {
		return nil
	}
	if match(n) {
		return n
	}
	kids, _ := n["children"].([]interface{})
	for _, k := range kids {
		if child, ok := k.(map[string]interface{}); ok {
			if found := findNode(child, match); found != nil {
				return found
			}
		}
	}
	return nil
}

// list is the list node id of a view's tile as it is stored now.
func (h *bujoHarness) list(view, id string) map[string]interface{} {
	h.t.Helper()
	w, ok := h.hub.HomeWidget(bujoTile(view))
	require.True(h.t, ok, "no tile %s", bujoTile(view))
	l := findNode(w.Root, func(n map[string]interface{}) bool { return n["type"] == "list" && n["id"] == id })
	require.NotNil(h.t, l, "tile %s has no list %q", bujoTile(view), id)
	return l
}

// row is the row with title in a tile's list, or nil.
func (h *bujoHarness) row(view, id, title string) map[string]interface{} {
	h.t.Helper()
	items, _ := h.list(view, id)["items"].([]interface{})
	for _, raw := range items {
		if it, _ := raw.(map[string]interface{}); it["title"] == title {
			return it
		}
	}
	return nil
}

// wantRow is row, which must be there.
func (h *bujoHarness) wantRow(view, id, title string) map[string]interface{} {
	h.t.Helper()
	r := h.row(view, id, title)
	require.NotNil(h.t, r, "tile %s shows no row %q", bujoTile(view), title)
	return r
}

// finish runs the queue past any undo window and checks that op ended
// done: in the queue's table, and as a client that sends the same frame
// again is told.
func (h *bujoHarness) finish(op string, resend func() map[string]interface{}) {
	h.t.Helper()
	h.now = h.now.Add(time.Minute)
	require.Equal(h.t, 1, h.run(), "queue entries run")
	var state, failure string
	require.NoError(h.t, h.db.QueryRow(`SELECT state, error FROM surface_item_actions WHERE op_id = ?`, op).Scan(&state, &failure))
	require.Equal(h.t, "done", state, "queue entry %s: %s", op, failure)
	drain(h.owner)
	res := resend()
	wantResult(h.t, res, true, protocol.ItemResultDuplicate, "")
	require.Equal(h.t, "done", res["entry_state"])
	require.Zero(h.t, h.provider.GetCallCount(), "a tile action called the AI provider")
}

// act sends a surface_item_action for the row with title of the today
// tile, as a client does, and returns its op id and the answer.
func (h *bujoHarness) act(title, action string, option *int, op string) (string, map[string]interface{}) {
	h.t.Helper()
	item, _ := h.wantRow("today", "bujo-today", title)["id"].(string)
	if op == "" {
		op = h.opID()
	}
	drain(h.owner)
	h.gw.handleSurfaceItemAction(h.owner, &protocol.SurfaceItemAction{
		Scope: "home", WidgetID: bujoTile("today"), NodeID: "bujo-today", ItemID: item, Action: action, OpID: op, Option: option,
	})
	return op, nextOfType(h.t, h.owner, string(protocol.TypeSurfaceItemResult))
}

// mark runs action on the row with title and waits for it to be done.
func (h *bujoHarness) mark(title, action string, option *int) {
	h.t.Helper()
	item, _ := h.wantRow("today", "bujo-today", title)["id"].(string)
	op, res := h.act(title, action, option, "")
	wantResult(h.t, res, true, surface.ItemQueued, "")
	h.finish(op, func() map[string]interface{} {
		// The row may have changed its offers; the op id is what counts.
		h.gw.handleSurfaceItemAction(h.owner, &protocol.SurfaceItemAction{
			Scope: "home", WidgetID: bujoTile("today"), NodeID: "bujo-today", ItemID: item, Action: action, OpID: op, Option: option,
		})
		return nextOfType(h.t, h.owner, string(protocol.TypeSurfaceItemResult))
	})
}

// compose sends a surface_compose for the today tile's capture line.
func (h *bujoHarness) compose(text, op string) map[string]interface{} {
	h.t.Helper()
	drain(h.owner)
	h.gw.handleSurfaceCompose(h.owner, &protocol.SurfaceCompose{
		Scope: "home", WidgetID: bujoTile("today"), NodeID: "bujo-today", Text: text, OpID: op,
	})
	return nextOfType(h.t, h.owner, string(protocol.TypeSurfaceItemResult))
}

func strs(v interface{}) []string {
	var out []string
	raw, _ := v.([]interface{})
	for _, x := range raw {
		s, _ := x.(string)
		out = append(out, s)
	}
	return out
}

func TestBujoJournalTiles(t *testing.T) {
	bin := bujoBinary(t)
	const (
		renew = "Renew the Acme certificate"
		draft = "Draft the projects.alpha plan"
		call  = "Call Rex"
	)
	seed := []string{renew, draft, "o Standup @09:30", "- The test broker listens on port 19999"}

	t.Run("a day of taps", func(t *testing.T) {
		h := newBujoHarness(t, bin, map[string]string{"plugin.bujo": "allow"}, seed...)

		// Every view is a tile, on the entry's page, drawn without error.
		pages, err := h.hub.HomePages()
		require.NoError(t, err)
		require.Len(t, pages, 2)
		require.Equal(t, "Journal", pages[1].Name)
		for i, v := range bujoViews {
			w, ok := h.hub.HomeWidget(bujoTile(v))
			require.True(t, ok, "no tile %s", bujoTile(v))
			assert.Equal(t, pages[1].ID, w.Page, "page of %s", w.ID)
			assert.Equal(t, i+1, w.Order, "order of %s", w.ID)
		}
		require.Empty(t, h.gw.pluginTileProblems())

		// The today tile speaks the journal vocabulary.
		today := h.list("today", "bujo-today")
		for title, icon := range map[string]string{renew: "bujo-task", draft: "bujo-task", "Standup": "bujo-event",
			"The test broker listens on port 19999": "bujo-note"} {
			assert.Equal(t, icon, h.wantRow("today", "bujo-today", title)["icon"], "icon of %q", title)
		}
		assert.Equal(t, "done", h.wantRow("today", "bujo-today", renew)["tap"])
		assert.Equal(t, []string{"done", "tomorrow", "later", "strike"}, strs(today["slider"]))
		assert.Equal(t, []string{"priority", "inspiration", "explore"}, strs(today["menu"]))
		comp, _ := today["compose"].(map[string]interface{})
		require.NotNil(t, comp, "the today list has no compose line")
		assert.Equal(t, "log", comp["plugin"].(map[string]interface{})["tool"])
		decl := map[string]map[string]interface{}{}
		for _, raw := range today["actions"].([]interface{}) {
			a := raw.(map[string]interface{})
			decl[a["id"].(string)] = a
		}
		assert.Equal(t, "bujo-migrated", decl["tomorrow"]["pending_icon"])
		assert.Len(t, decl["later"]["options"], 5)
		// The evening's list and its button are in the ritual tile.
		h.wantRow("ritual", "bujo-ritual-evening", renew)
		assert.NotNil(t, h.list("ritual", "bujo-ritual-reflection")["compose"])
		before := h.tapEvents()

		// Capture: a line typed into the compose line is a new open task.
		op := h.opID()
		res := h.compose(call, op)
		wantResult(t, res, true, surface.ItemQueued, "")
		h.finish(op, func() map[string]interface{} { return h.compose(call, op) })
		assert.Equal(t, "bujo-task", h.wantRow("today", "bujo-today", call)["icon"])
		got := h.entry(call, "list")
		assert.Equal(t, "task", got.Type)
		assert.Equal(t, "open", got.Status)

		// Complete: the bullet's tap is the row's `tap` action.
		tap, _ := h.wantRow("today", "bujo-today", call)["tap"].(string)
		h.mark(call, tap, nil)
		row := h.wantRow("today", "bujo-today", call)
		assert.Equal(t, "bujo-done", row["icon"])
		assert.Equal(t, "reopen", row["tap"])
		assert.Equal(t, "completed", h.entry(call, "list").Status)

		// Migrate: the task stays on today with its mark, and an open
		// copy of the same thread is on tomorrow.
		h.mark(renew, "tomorrow", nil)
		row = h.wantRow("today", "bujo-today", renew)
		assert.Equal(t, "bujo-migrated", row["icon"])
		assert.Contains(t, row["meta"], "→")
		assert.Empty(t, row["trailing"], "a migrated row offers nothing")
		was := h.entry(renew, "list")
		assert.Equal(t, "migrated", was.Status)
		now := h.entry(renew, "list", "--date", "tomorrow")
		assert.Equal(t, "open", now.Status)
		assert.Equal(t, was.Thread, now.Thread)

		// Schedule: the second choice of the Later menu is next month.
		next := 1
		h.mark(draft, "later", &next)
		assert.Equal(t, "bujo-scheduled", h.wantRow("today", "bujo-today", draft)["icon"])
		assert.Equal(t, "scheduled", h.entry(draft, "list").Status)
		future := h.entry(draft, "future", "list")
		assert.Equal(t, "open", future.Status)
		assert.Equal(t, "future", future.Scope)
		assert.Regexp(t, `^\d{4}-\d{2}$`, future.Month, "the copy's month")
		// The future tile was drawn again with it.
		w, _ := h.hub.HomeWidget(bujoTile("future"))
		assert.NotNil(t, findNode(w.Root, func(n map[string]interface{}) bool {
			for _, raw := range listRows(n) {
				if raw["title"] == draft {
					return true
				}
			}
			return false
		}), "the future tile does not show the scheduled task")

		// Close the day: every task has its mark, so the button is the
		// plain one. It arrives as a surface_event and is acked.
		w, _ = h.hub.HomeWidget(bujoTile("ritual"))
		button := findNode(w.Root, func(n map[string]interface{}) bool { return n["type"] == "action" && n["action_id"] == "day-close" })
		require.NotNil(t, button, "the ritual tile has no day-close button")
		assert.Equal(t, "Close the day", button["label"])
		drain(h.owner)
		h.gw.handleSurfaceEvent(context.Background(), h.owner,
			&protocol.SurfaceEvent{ActionID: "day-close", WidgetID: bujoTile("ritual"), RequestID: "close-1"})
		ack := waitFrameOf(t, h.owner, string(protocol.TypeSurfaceAck))
		assert.Equal(t, true, ack["ok"])
		assert.Equal(t, "close-1", ack["request_id"])
		w, _ = h.hub.HomeWidget(bujoTile("ritual"))
		line, _ := w.Root["value"].(string)
		assert.True(t, strings.HasPrefix(line, "Day closed · 1 done"), "the ritual tile shows %q", line)
		var review struct{ Closed bool }
		require.NoError(t, json.Unmarshal([]byte(h.cli("review", "status", "--json")), &review))
		assert.True(t, review.Closed, "the journal does not have the day closed")

		// bujo recorded every entry change as a tap (the line, its mark,
		// and for each move the mark and the copy), the tool policy
		// judged each tool, and none of it was a model turn.
		assert.Equal(t, 6, h.tapEvents()-before)
		allowed := map[string]bool{}
		for _, r := range h.audit.records() {
			if r.Decision == policy.Allow {
				allowed[r.Class] = true
			}
		}
		for _, tool := range []string{"log", "complete", "migrate", "schedule", "review_close"} {
			assert.True(t, allowed["plugin.bujo."+tool], "no allow recorded for plugin.bujo.%s", tool)
		}
		assert.Empty(t, h.gw.pluginTileProblems())
		assert.Zero(t, h.provider.GetCallCount(), "the AI provider was called")
	})

	t.Run("a strike from the stale tile", func(t *testing.T) {
		h := newBujoHarness(t, bin, map[string]string{"plugin.bujo": "allow"}, renew)
		// Moved once is stale here; the move puts an open copy in the
		// future log under someday, which the Stale tile lists (a copy on
		// a later day or month is left off it until then).
		h.cli("config", "set", "--nag-migrations", "1")
		h.cli("schedule", h.entry(renew, "list").ID)
		h.gw.pluginTiles.markAll()
		h.gw.drawDirtyPluginTiles(context.Background())
		item, _ := h.wantRow("stale", "bujo-stale", renew)["id"].(string)
		require.NotEmpty(t, item)

		send := func(op string) map[string]interface{} {
			drain(h.owner)
			h.gw.handleSurfaceItemAction(h.owner, &protocol.SurfaceItemAction{
				Scope: "home", WidgetID: bujoTile("stale"), NodeID: "bujo-stale", ItemID: item, Action: "strike", OpID: op,
			})
			return nextOfType(h.t, h.owner, string(protocol.TypeSurfaceItemResult))
		}
		op := h.opID()
		wantResult(t, send(op), true, surface.ItemQueued, "")
		// While the strike waits out its undo window the row takes no
		// other gesture: a done made now would run after the strike and
		// fail in bujo.
		drain(h.owner)
		h.gw.handleSurfaceItemAction(h.owner, &protocol.SurfaceItemAction{
			Scope: "home", WidgetID: bujoTile("stale"), NodeID: "bujo-stale", ItemID: item, Action: "done", OpID: h.opID(),
		})
		wantResult(t, nextOfType(h.t, h.owner, string(protocol.TypeSurfaceItemResult)), false, "", "busy")
		h.finish(op, func() map[string]interface{} { return send(op) })

		// The task is struck in the journal, and the tile the tap came
		// from was drawn again without it, so it cannot be struck twice.
		var struck []bujoEntry
		for _, e := range h.entries("future", "list", "--status", "cancelled") {
			if e.Text == renew {
				struck = append(struck, e)
			}
		}
		require.Len(t, struck, 1, "the future copy is not cancelled")
		assert.Nil(t, h.row("stale", "bujo-stale", renew), "the struck task is still on the Stale tile")
		assert.Zero(t, h.provider.GetCallCount(), "the AI provider was called")
	})

	t.Run("a tracker from its tile", func(t *testing.T) {
		h := newBujoHarness(t, bin, map[string]string{"plugin.bujo": "allow"})
		// A tracker, made from its tile and ticked for today.
		h.done(h.composeOn(bujoTile("trackers"), "bujo-trackers-new", "Walk Rex"))
		// Today's square is the accented one (bujo's own clock decides it).
		w, _ := h.hub.HomeWidget(bujoTile("trackers"))
		square := findNode(w.Root, func(n map[string]interface{}) bool {
			id, _ := n["action_id"].(string)
			return strings.HasPrefix(id, "trk.walk-rex.") && n["tone"] == "accent"
		})
		require.NotNil(t, square, "the trackers tile has no square for today")
		today := strings.TrimPrefix(square["action_id"].(string), "trk.walk-rex.")
		drain(h.owner)
		h.gw.handleSurfaceEvent(context.Background(), h.owner,
			&protocol.SurfaceEvent{ActionID: "trk.walk-rex." + today, WidgetID: bujoTile("trackers"), RequestID: "tick-1"})
		ack := waitFrameOf(t, h.owner, string(protocol.TypeSurfaceAck))
		require.Equal(t, true, ack["ok"], "tick: %v", ack)
		w, _ = h.hub.HomeWidget(bujoTile("trackers"))
		square = findNode(w.Root, func(n map[string]interface{}) bool { return n["action_id"] == "trk.walk-rex."+today })
		assert.Equal(t, true, square["on"], "today is not filled")

		assert.Zero(t, h.provider.GetCallCount(), "the AI provider was called")
	})

	t.Run("collections open as sheets", func(t *testing.T) {
		h := newBujoHarness(t, bin, map[string]string{"plugin.bujo": "allow"})
		h.owner.setSheetCapable(true)
		other := h.listClient("other")
		other.setJournalCapable(true)
		other.setSheetCapable(true)
		tile := bujoTile("collections")

		// A collection of each kind, from the index's compose line.
		for _, line := range []string{"Packing list", "records: Gifts", "tracker: Stretch"} {
			h.done(h.composeOn(tile, "bujo-collections", line))
		}
		for title, kind := range map[string]string{"Packing list": "bullets", "Gifts": "records", "Stretch": "tracker"} {
			assert.Equal(t, kind, h.wantRow("collections", "bujo-collections", title)["meta"], title)
		}
		// The tile is the index and nothing else: one list.
		w, _ := h.hub.HomeWidget(tile)
		lists := 0
		var count func(n map[string]interface{})
		count = func(n map[string]interface{}) {
			if n["type"] == "list" {
				lists++
			}
			kids, _ := n["children"].([]interface{})
			for _, k := range kids {
				if c, ok := k.(map[string]interface{}); ok {
					count(c)
				}
			}
		}
		count(w.Root)
		assert.Equal(t, 1, lists, "lists on the collections tile")

		// A row that opens nothing, and a connection that cannot open.
		taskless := h.open(h.owner, bujoTile("trackers"), "bujo-trackers-new", "nope")
		assert.Equal(t, false, taskless["ok"])
		plain := h.listClient("plain")
		refused := h.open(plain, tile, "bujo-collections", "gifts")
		assert.Equal(t, protocol.ItemCodeForbidden, refused["code"])

		// Bullets: open, add a line, edit it, strike it.
		res := h.open(h.owner, tile, "bujo-collections", "packing-list")
		require.Equal(t, true, res["ok"], "open: %v", res)
		packing, _ := res["sheet_id"].(string)
		require.True(t, surface.IsPluginSheet(packing), "sheet id %q", packing)
		sent, _ := res["widget"].(map[string]interface{})
		assert.Equal(t, packing, sent["id"])
		assert.Equal(t, "Packing list", sent["title"])
		// The sheet is no tile: the home screen does not hold it, a
		// snapshot for the connection that opened it does.
		snap, err := h.hub.HomeSnapshotFor(true)
		require.NoError(t, err)
		for _, sw := range snap.Widgets {
			assert.NotEqual(t, packing, sw.ID, "the sheet is on the home screen")
		}
		ids := func(c *Client) []string {
			drain(c)
			h.gw.sendHomeSnapshot(c)
			var out []string
			ws, _ := nextOfType(t, c, string(protocol.TypeSurfaceOp))["widgets"].([]interface{})
			for _, raw := range ws {
				m, _ := raw.(map[string]interface{})
				id, _ := m["id"].(string)
				out = append(out, id)
			}
			return out
		}
		assert.Contains(t, ids(h.owner), packing)
		assert.NotContains(t, ids(other), packing)

		drain(other)
		h.done(h.composeOn(packing, "bujo-col-packing-list", ". Pack the charger"))
		row := h.sheetRow(packing, "bujo-col-packing-list", "Pack the charger")
		require.NotNil(t, row)
		// Nothing about the sheet went to the connection that has not
		// opened it; the tile's new count did.
		for _, f := range itemFrames(t, other) {
			raw, _ := json.Marshal(f)
			assert.NotContains(t, string(raw), packing, "a sheet op reached another connection")
			assert.NotContains(t, string(raw), "Pack the charger")
		}
		assert.Equal(t, "1", h.wantRow("collections", "bujo-collections", "Packing list")["badge"])
		raw, _ := json.Marshal(mustWidget(t, h, tile).Root)
		assert.NotContains(t, string(raw), "Pack the charger", "the tile shows what a collection holds")

		item, _ := row["id"].(string)
		assert.Equal(t, "Pack the charger", row["input_text"])
		h.done(h.actOn(packing, "bujo-col-packing-list", item, "edit", "Pack both chargers"))
		row = h.sheetRow(packing, "bujo-col-packing-list", "Pack both chargers")
		require.NotNil(t, row, "the edited line is not on the sheet")
		h.done(h.actOn(packing, "bujo-col-packing-list", item, "strike", ""))
		assert.Equal(t, true, h.sheetRow(packing, "bujo-col-packing-list", "Pack both chargers")["struck"])
		assert.Equal(t, "0", h.wantRow("collections", "bujo-collections", "Packing list")["badge"])

		// Records: add, edit, a refused edit, remove.
		res = h.open(h.owner, tile, "bujo-collections", "gifts")
		require.Equal(t, true, res["ok"], "open: %v", res)
		gifts, _ := res["sheet_id"].(string)
		h.done(h.composeOn(gifts, "bujo-rec-gifts", "who: Rex; what: A ball"))
		row = h.sheetRow(gifts, "bujo-rec-gifts", "A ball")
		require.NotNil(t, row, "the record is not on the sheet")
		assert.Equal(t, "who: Rex", row["subtitle"])
		assert.Equal(t, "what: A ball; who: Rex", row["input_text"])
		item, _ = row["id"].(string)
		h.done(h.actOn(gifts, "bujo-rec-gifts", item, "edit", "who: Rex; what: A kite"))
		require.NotNil(t, h.sheetRow(gifts, "bujo-rec-gifts", "A kite"))
		assert.Nil(t, h.sheetRow(gifts, "bujo-rec-gifts", "A ball"))
		bad := h.actOn(gifts, "bujo-rec-gifts", item, "edit", "who: Rex; a kite")
		require.Equal(t, true, bad["ok"])
		assert.Equal(t, "failed", bad["state"])
		assert.Contains(t, bad["error"], "has no colon")
		require.NotNil(t, h.sheetRow(gifts, "bujo-rec-gifts", "A kite"), "a refused edit changed the record")
		// A line that is no record fails with bujo's reason, too.
		bad = h.composeOn(gifts, "bujo-rec-gifts", "who: Rex; a ball")
		assert.Equal(t, "failed", bad["state"])
		assert.Contains(t, bad["error"], "has no colon")
		assert.Equal(t, "1", h.wantRow("collections", "bujo-collections", "Gifts")["badge"])
		h.done(h.actOn(gifts, "bujo-rec-gifts", item, "remove", ""))
		assert.Nil(t, h.sheetRow(gifts, "bujo-rec-gifts", "A kite"), "the removed record is still on the sheet")
		assert.Equal(t, "0", h.wantRow("collections", "bujo-collections", "Gifts")["badge"])
		assert.NotContains(t, h.cli("collection", "show", "Gifts"), "A kite")

		// A tracker opens too; a fifth sheet would be one too many, and
		// the same sheet is shared by the connections that open it.
		res = h.open(h.owner, tile, "bujo-collections", "stretch")
		require.Equal(t, true, res["ok"], "open: %v", res)
		stretch, _ := res["sheet_id"].(string)
		res = h.open(other, tile, "bujo-collections", "gifts")
		require.Equal(t, true, res["ok"], "open: %v", res)
		assert.Equal(t, gifts, res["sheet_id"])

		// Renamed from its sheet: the sheet and the tile both follow.
		h.done(h.actOn(gifts, "bujo-col-manage", "rename", "rename", "Presents"))
		assert.Equal(t, "Presents", mustWidget(t, h, gifts).Title)
		h.wantRow("collections", "bujo-collections", "Presents")

		// Closed: the sheet goes when the last connection lets go, by a
		// frame or by going away.
		h.gw.handleSurfaceSheetClose(h.owner, &protocol.SurfaceSheetClose{SheetID: gifts})
		_, still := h.hub.HomeWidget(gifts)
		assert.True(t, still, "a sheet another connection holds was removed")
		h.gw.releaseClientSheets(other)
		_, still = h.hub.HomeWidget(gifts)
		assert.False(t, still, "a sheet nobody holds is still stored")
		h.gw.handleSurfaceSheetClose(h.owner, &protocol.SurfaceSheetClose{SheetID: packing})
		h.gw.handleSurfaceSheetClose(h.owner, &protocol.SurfaceSheetClose{SheetID: stretch})
		for _, id := range []string{packing, stretch} {
			_, still = h.hub.HomeWidget(id)
			assert.False(t, still, "sheet %s outlived its close", id)
		}
		// A closed sheet takes no more row actions.
		drain(h.owner)
		h.gw.handleSurfaceItemAction(h.owner, &protocol.SurfaceItemAction{
			Scope: "home", WidgetID: packing, NodeID: "bujo-col-packing-list", ItemID: item, Action: "strike", OpID: h.opID(),
		})
		assert.Equal(t, false, nextOfType(t, h.owner, string(protocol.TypeSurfaceItemResult))["ok"])

		assert.Empty(t, h.gw.pluginTileProblems())
		assert.Zero(t, h.provider.GetCallCount(), "the AI provider was called")
	})

	t.Run("a record the policy keeps", func(t *testing.T) {
		h := newBujoHarness(t, bin, map[string]string{"plugin.bujo": "allow", "plugin.bujo.collection_record_remove": "deny"})
		h.owner.setSheetCapable(true)
		h.cli("collection", "create", "Gifts", "--kind", "records")
		h.cli("collection", "add", "Gifts", "--line", "who: Rex; what: A ball")
		h.gw.pluginTiles.markAll()
		h.gw.drawDirtyPluginTiles(context.Background())
		res := h.open(h.owner, bujoTile("collections"), "bujo-collections", "gifts")
		require.Equal(t, true, res["ok"], "open: %v", res)
		gifts, _ := res["sheet_id"].(string)
		row := h.sheetRow(gifts, "bujo-rec-gifts", "A ball")
		require.NotNil(t, row)
		item, _ := row["id"].(string)
		head := h.head()
		drain(h.owner)
		h.gw.handleSurfaceItemAction(h.owner, &protocol.SurfaceItemAction{
			Scope: "home", WidgetID: gifts, NodeID: "bujo-rec-gifts", ItemID: item, Action: "remove", OpID: h.opID(),
		})
		wantResult(t, nextOfType(t, h.owner, string(protocol.TypeSurfaceItemResult)), false, "", protocol.ItemCodeNotAllowed)
		h.now = h.now.Add(time.Minute)
		assert.Zero(t, h.run(), "a refused tap was queued")
		assert.Equal(t, head, h.head(), "the journal has a new commit")
		assert.Contains(t, h.cli("collection", "show", "Gifts"), "A ball")
		assert.Zero(t, h.provider.GetCallCount(), "the AI provider was called")
	})

	t.Run("a client from before sheets", func(t *testing.T) {
		h := newBujoHarness(t, bin, map[string]string{"plugin.bujo": "allow"})
		h.cli("collection", "create", "Gifts", "--kind", "records")
		h.cli("collection", "add", "Gifts", "--line", "who: Rex; what: A ball")
		h.gw.pluginTiles.markAll()
		h.gw.drawDirtyPluginTiles(context.Background())
		// It is sent the index like any tile, and a row's detail tells
		// it where the collection can be read, never what it holds.
		drain(h.owner)
		h.gw.sendHomeSnapshot(h.owner)
		raw, _ := json.Marshal(nextOfType(t, h.owner, string(protocol.TypeSurfaceOp)))
		assert.Contains(t, string(raw), `"title":"Gifts"`)
		assert.NotContains(t, string(raw), "A ball")
		detail, _ := h.wantRow("collections", "bujo-collections", "Gifts")["detail"].(string)
		assert.NotEmpty(t, detail)
		// It cannot open one, and nothing is drawn for it.
		res := h.open(h.owner, bujoTile("collections"), "bujo-collections", "gifts")
		assert.Equal(t, protocol.ItemCodeForbidden, res["code"])
		assert.Empty(t, h.gw.heldSheets(h.owner))
		assert.Zero(t, h.provider.GetCallCount(), "the AI provider was called")
	})

	t.Run("a tool the policy refuses", func(t *testing.T) {
		h := newBujoHarness(t, bin, map[string]string{"plugin.bujo": "allow", "plugin.bujo.complete": "deny"}, renew)
		head := h.head()

		_, res := h.act(renew, "done", nil, "")
		wantResult(t, res, false, "", protocol.ItemCodeNotAllowed)
		h.now = h.now.Add(time.Minute)
		assert.Zero(t, h.run(), "a refused tap was queued")

		assert.Equal(t, head, h.head(), "the journal has a new commit")
		assert.Equal(t, "open", h.entry(renew, "list").Status)
		assert.Equal(t, "bujo-task", h.wantRow("today", "bujo-today", renew)["icon"])
		assert.Zero(t, h.tapEvents())
		assert.Zero(t, h.provider.GetCallCount(), "the AI provider was called")
	})
}

func mustWidget(t *testing.T, h *bujoHarness, id string) *surface.Widget {
	t.Helper()
	w, ok := h.hub.HomeWidget(id)
	require.True(t, ok, "no widget %s", id)
	return w
}

// open sends a surface_sheet_open for a row and returns the answer.
func (h *bujoHarness) open(c *Client, widget, node, item string) map[string]interface{} {
	h.t.Helper()
	drain(c)
	h.gw.handleSurfaceSheetOpen(context.Background(), c, &protocol.SurfaceSheetOpen{
		Scope: "home", WidgetID: widget, NodeID: node, ItemID: item, RequestID: "open-" + item,
	})
	res := nextOfType(h.t, c, string(protocol.TypeSurfaceSheet))
	require.Equal(h.t, "open-"+item, res["request_id"])
	return res
}

// sheetRow is the row with title in a list of any stored widget, or nil.
func (h *bujoHarness) sheetRow(widget, node, title string) map[string]interface{} {
	h.t.Helper()
	w := mustWidget(h.t, h, widget)
	l := findNode(w.Root, func(n map[string]interface{}) bool { return n["type"] == "list" && n["id"] == node })
	require.NotNil(h.t, l, "widget %s has no list %q", widget, node)
	for _, it := range listRows(l) {
		if it["title"] == title {
			return it
		}
	}
	return nil
}

// settle runs the queue past any undo window and reports how op ended.
func (h *bujoHarness) settle(op string, res map[string]interface{}) map[string]interface{} {
	h.t.Helper()
	if res["ok"] != true {
		return res
	}
	h.now = h.now.Add(time.Minute)
	require.Equal(h.t, 1, h.run(), "queue entries run")
	var state, failure string
	require.NoError(h.t, h.db.QueryRow(`SELECT state, error FROM surface_item_actions WHERE op_id = ?`, op).Scan(&state, &failure))
	return map[string]interface{}{"ok": true, "state": state, "error": failure}
}

// composeOn types a line into a list's compose line on a widget and runs
// it to the end.
func (h *bujoHarness) composeOn(widget, node, text string) map[string]interface{} {
	h.t.Helper()
	op := h.opID()
	drain(h.owner)
	h.gw.handleSurfaceCompose(h.owner, &protocol.SurfaceCompose{Scope: "home", WidgetID: widget, NodeID: node, Text: text, OpID: op})
	return h.settle(op, nextOfType(h.t, h.owner, string(protocol.TypeSurfaceItemResult)))
}

// actOn runs a row action, with typed text when the action asks for it,
// to the end.
func (h *bujoHarness) actOn(widget, node, item, action, text string) map[string]interface{} {
	h.t.Helper()
	op := h.opID()
	drain(h.owner)
	h.gw.handleSurfaceItemAction(h.owner, &protocol.SurfaceItemAction{
		Scope: "home", WidgetID: widget, NodeID: node, ItemID: item, Action: action, OpID: op, Text: text,
	})
	return h.settle(op, nextOfType(h.t, h.owner, string(protocol.TypeSurfaceItemResult)))
}

func (h *bujoHarness) done(res map[string]interface{}) {
	h.t.Helper()
	require.Equal(h.t, true, res["ok"], "refused: %v", res)
	require.Equal(h.t, "done", res["state"], "failed: %v", res["error"])
}

// listRows is the rows of a list node.
func listRows(n map[string]interface{}) []map[string]interface{} {
	var out []map[string]interface{}
	items, _ := n["items"].([]interface{})
	for _, raw := range items {
		if it, ok := raw.(map[string]interface{}); ok {
			out = append(out, it)
		}
	}
	return out
}

package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/config"
	"conduit/internal/plugins"
	"conduit/internal/surface"
)

// A plugin whose view gives its tile size limits, one of them out of
// range and one of them unknown, and whose width follows a file so a
// test can change it between draws.
const sizedPlugin = `#!/bin/sh
case "$2" in
manifest) cat <<'JSON'
{"protocol":1,"name":"acme","version":"0.1","description":"Acme.","guide":"",
 "tools":[{"name":"noop","description":"Nothing.","input_schema":{"type":"object"},"effect":"read"}],
 "views":[{"name":"today","title":"Today","description":"Today."}]}
JSON
;;
view)
  width=fixed
  [ -f "$ACME_DIR/width" ] && width=$(cat "$ACME_DIR/width")
  printf '{"ok":true,"width":"%s","max_height":50,"compact":"tiny","root":{"type":"text","value":"x"}}\n' "$width"
;;
*) exit 2;;
esac
`

// A view's size limits are kept as the tile's base size, cleaned, exactly
// as the view gives them on every draw; a client that declared
// surface.layout.v1 is sent them, any other is not.
func TestPluginTileSize(t *testing.T) {
	h := newPluginTileHarnessWith(t, sizedPlugin, []string{"today"}, nil)
	h.owner.Owner = true
	h.owner.setLayoutCapable(true)
	w, ok := h.hub.HomeWidget(acmeToday)
	if !ok || w.Size == nil || *w.Size != (surface.TileSize{Width: "fixed", MaxHeight: 120}) || w.Width != "fixed" || w.MaxHeight != 120 || w.Compact != "" {
		t.Fatalf("stored tile = %+v size %+v", w, w.Size)
	}
	raw, _ := json.Marshal(h.homeTile(h.owner, acmeToday))
	if !strings.Contains(string(raw), `"width":"fixed"`) || !strings.Contains(string(raw), `"max_height":120`) {
		t.Fatalf("a layout client's tile = %s", raw)
	}
	older := h.listClient("older")
	older.Owner = true
	raw, _ = json.Marshal(h.homeTile(older, acmeToday))
	if strings.Contains(string(raw), `"width"`) || strings.Contains(string(raw), "max_height") {
		t.Fatalf("an older client's tile = %s", raw)
	}

	// The next draw gives exactly the view's values: fill clears the
	// width. Both kinds of client get the put, each in its own form.
	h.writeFile("width", "fill")
	drain(h.owner)
	drain(older)
	h.draw()
	if w, _ = h.hub.HomeWidget(acmeToday); w.Width != "" || w.MaxHeight != 120 {
		t.Fatalf("after a draw = %+v", w)
	}
	put := waitFrame(t, h.owner)
	raw, _ = json.Marshal(put)
	if !strings.Contains(string(raw), `"max_height":120`) {
		t.Fatalf("a layout client's put = %s", raw)
	}
	raw, _ = json.Marshal(waitFrame(t, older))
	if strings.Contains(string(raw), "max_height") {
		t.Fatalf("an older client's put = %s", raw)
	}
}

func (h *pluginTileHarness) writeFile(name, content string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.dir, name), []byte(content), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// A tile's base size is saved with it; a size that cannot be read is left
// out and the tile kept.
func TestHomeStoreKeepsSize(t *testing.T) {
	db := openHomeDB(t)
	var warned []string
	store := homeStore{db: func() *sql.DB { return db }, warn: func(msg string, _ ...any) { warned = append(warned, msg) }}
	root := surface.Node{"type": "text", "value": "x"}
	in := []*surface.Widget{
		{ID: "sized", Root: root, Size: &surface.TileSize{Width: "fixed", MaxHeight: 520}},
		{ID: "plain", Root: root},
	}
	if err := store.SaveHome(in); err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := db.QueryRow(`SELECT size FROM surface_home_widgets WHERE id = 'plain'`).Scan(&raw); err != nil || raw != "" {
		t.Fatalf("no size saved as %q %v", raw, err)
	}
	if _, err := db.Exec(`INSERT INTO surface_home_widgets (id, title, root, size) VALUES ('broken', '', '{"type":"divider"}', '{nope')`); err != nil {
		t.Fatal(err)
	}
	out, err := store.LoadHome()
	if err != nil || len(out) != 3 {
		t.Fatalf("load: %v %v", out, err)
	}
	got := map[string]*surface.TileSize{}
	for _, w := range out {
		got[w.ID] = w.Size
	}
	if got["sized"] == nil || *got["sized"] != (surface.TileSize{Width: "fixed", MaxHeight: 520}) || got["plain"] != nil || got["broken"] != nil {
		t.Errorf("sizes = %v", got)
	}
	if len(warned) != 1 {
		t.Errorf("warnings = %q", warned)
	}
}

// An entry's page_layout goes on the page the gateway makes for it, and
// at the next start on a page that has none; a layout the agent set is
// never replaced.
func TestPluginEntryPageLayout(t *testing.T) {
	h := &pluginTileHarness{listHarness: newListHarness(t), dir: t.TempDir()}
	path := filepath.Join(h.dir, "acme")
	if err := os.WriteFile(path, []byte(sizedPlugin), 0o700); err != nil {
		t.Fatal(err)
	}
	columns := &surface.PageLayout{Kind: "columns", Widths: []float64{0.5, 0.5}}
	load := func() {
		h.gw.plugins = plugins.Load(context.Background(), config.PluginsConfig{Entries: []config.PluginEntry{
			{Name: "acme", Path: path, Env: map[string]string{"ACME_DIR": h.dir}, Tiles: []string{"today"}, Page: "Acme", PageLayout: columns},
		}}, "", nil)
		if !h.gw.plugins[0].Loaded() {
			t.Fatalf("plugin not loaded: %v", h.gw.plugins[0].Err)
		}
		h.gw.initPluginTiles()
		h.gw.placePluginTiles()
	}
	layoutOf := func() *surface.PageLayout {
		t.Helper()
		pages, err := h.hub.HomePages()
		if err != nil || len(pages) != 2 || pages[1].Name != "Acme" {
			t.Fatalf("pages = %+v %v", pages, err)
		}
		return pages[1].Layout
	}
	load()
	if l := layoutOf(); l == nil || l.Kind != "columns" {
		t.Fatalf("made page layout = %+v", l)
	}
	// Cleared (the grid): the next start sets it again.
	if _, _, err := h.hub.SetHomePageLayout("Acme", nil); err != nil {
		t.Fatal(err)
	}
	load()
	if l := layoutOf(); l == nil || l.Kind != "columns" {
		t.Fatalf("a page with no layout = %+v", l)
	}
	// One the agent set stays.
	if _, _, err := h.hub.SetHomePageLayout("Acme", &surface.PageLayout{Kind: "master"}); err != nil {
		t.Fatal(err)
	}
	load()
	if l := layoutOf(); l == nil || l.Kind != "master" {
		t.Fatalf("the agent's layout was replaced: %+v", l)
	}
}

// A page's layout is saved with the pages; one that cannot be used is left
// out and the page kept.
func TestHomeStoreKeepsPageLayout(t *testing.T) {
	db := openHomeDB(t)
	var warned []string
	store := homeStore{db: func() *sql.DB { return db }, warn: func(msg string, _ ...any) { warned = append(warned, msg) }}
	pages := []surface.Page{
		{ID: "main", Name: "Home"},
		{ID: "music", Name: "Music", Base: &surface.PageLayout{Kind: "master", Side: "leading", Ratio: 0.6, Hero: "plugin.spot.now"}},
	}
	if err := store.SaveHomePages(pages, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO surface_home_pages (id, name, pos, layout) VALUES ('odd', 'Odd', 2, '{"kind":"tabs"}')`); err != nil {
		t.Fatal(err)
	}
	out, err := store.LoadHomePages()
	if err != nil || len(out) != 3 {
		t.Fatalf("load: %+v %v", out, err)
	}
	if out[0].Base != nil || out[1].Base == nil || out[1].Base.Hero != "plugin.spot.now" || out[2].Base != nil {
		t.Fatalf("layouts = %+v", out)
	}
	if len(warned) != 1 {
		t.Fatalf("warnings = %q", warned)
	}
}

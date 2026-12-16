package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/media"
	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// A plugin whose views are whatever the test wrote: `today` prints
// $ACME_DIR/root and the sheet `room` prints $ACME_DIR/sheet.
const picturePlugin = `#!/bin/sh
D="$ACME_DIR"
[ -e "$D/root" ] || echo '{"type":"text","value":"empty"}' > "$D/root"
[ -e "$D/sheet" ] || echo '{"type":"text","value":"empty"}' > "$D/sheet"
case "$2" in
manifest) cat <<'JSON'
{"protocol":1,"name":"acme","version":"0.1","description":"Acme pictures.","guide":"",
 "tools":[{"name":"noop","description":"Nothing.","input_schema":{"type":"object"},"effect":"read"}],
 "views":[{"name":"today","title":"Now","description":"Now playing."},
          {"name":"room","title":"Room","description":"One room.","sheet":true}]}
JSON
;;
view)
  case "$3" in
  room) printf '{"ok":true,"root":%s}\n' "$(cat "$D/sheet")";;
  *) printf '{"ok":true,"root":%s}\n' "$(cat "$D/root")";;
  esac
;;
call) cat > /dev/null; echo '{"ok":true}';;
*) exit 2;;
esac
`

// pictureHarness is a plugin tile harness with a media store and a web
// server of invented cover art that counts what it is asked for.
type pictureHarness struct {
	*pluginTileHarness
	srv  *httptest.Server
	mu   sync.Mutex
	hits map[string]int
}

func newPictureHarness(t *testing.T) *pictureHarness {
	t.Helper()
	h := &pictureHarness{pluginTileHarness: newPluginTileHarnessWith(t, picturePlugin, []string{"today"}, nil), hits: map[string]int{}}
	h.owner.Owner = true
	h.owner.setJournalCapable(true)
	h.owner.setSheetCapable(true)
	store, err := media.NewStore(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	h.gw.media = store
	if h.gw.config == nil {
		h.gw.config = &config.Config{}
	}
	covers := map[string][]byte{"/a.png": mediaTestPNG(t, 12, 8), "/b.png": mediaTestPNG(t, 6, 6)}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.hits[r.URL.Path]++
		h.mu.Unlock()
		data, ok := covers[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(data)
	}))
	t.Cleanup(h.srv.Close)
	h.gw.mediaHTTPClient = h.srv.Client()
	return h
}

func (h *pictureHarness) asked(path string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.hits[path]
}

func (h *pictureHarness) write(name, format string, args ...interface{}) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.dir, name), []byte(fmt.Sprintf(format, args...)), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *pictureHarness) stored(id string) string {
	h.t.Helper()
	w, ok := h.hub.HomeWidget(id)
	if !ok {
		h.t.Fatalf("no widget %s", id)
	}
	raw, _ := json.Marshal(w.Root)
	return string(raw)
}

// A plugin's picture is fetched into the media store once, however often
// the tile is drawn, and an unchanged tile still writes nothing.
func TestPluginTileImages(t *testing.T) {
	h := newPictureHarness(t)
	h.write("root", `{"type":"stack","children":[
	  {"type":"image","id":"cover","url":"%s/a.png","alt":"Cover of Paper Lanterns","fit":"cover","height":64},
	  {"type":"text","value":"Paper Lanterns"}]}`, h.srv.URL)
	h.draw()
	got := h.stored(acmeToday)
	item, err := h.gw.media.Stat(media.IDOf(mediaTestPNG(t, 12, 8)))
	if err != nil {
		t.Fatalf("the cover is not in the media store: %v", err)
	}
	for _, want := range []string{`"media":"` + item.ID + `"`, `"media_type":"image/png"`, `"w":12`, `"h":8`, `"id":"cover"`} {
		if !strings.Contains(got, want) {
			t.Fatalf("the stored tile lacks %s: %s", want, got)
		}
	}
	if len(h.gw.pluginTileProblems()) != 0 {
		t.Fatalf("problems = %v", h.gw.pluginTileProblems())
	}

	// Drawn again, unchanged: no fetch, no write, nothing sent.
	drain(h.owner)
	h.draw()
	h.draw()
	if n := h.asked("/a.png"); n != 1 {
		t.Fatalf("the cover was fetched %d times", n)
	}
	if fs := frames(h.owner); len(fs) != 0 {
		t.Fatalf("an unchanged tile was written again: %v", fs)
	}

	// The image is one a media sweep keeps while the tile shows it.
	ids, err := h.hub.HomeMediaIDsErr()
	if err != nil || len(ids) != 1 || ids[0] != item.ID {
		t.Fatalf("home media ids = %v, %v", ids, err)
	}

	// Swept from the store all the same (nothing showed it for a week):
	// the address is fetched again rather than a dead id handed out.
	if _, err := h.gw.media.Prune(0, func(string) bool { return false }); err != nil {
		t.Fatal(err)
	}
	h.write("root", `{"type":"stack","children":[
	  {"type":"image","id":"cover","url":"%s/a.png"},{"type":"text","value":"Glass Harbor"}]}`, h.srv.URL)
	h.draw()
	if n := h.asked("/a.png"); n != 2 {
		t.Fatalf("after the sweep the cover was fetched %d times", n)
	}
	if _, err := h.gw.media.Stat(item.ID); err != nil {
		t.Fatalf("the cover was not stored again: %v", err)
	}
}

// A picture that cannot be fetched, a path and a media id of the plugin's
// own choosing leave the tile drawn without them, and a failed address is
// left alone for a while.
func TestPluginTileImageFailures(t *testing.T) {
	h := newPictureHarness(t)
	secret := filepath.Join(h.dir, "private.png")
	if err := os.WriteFile(secret, mediaTestPNG(t, 4, 4), 0o600); err != nil {
		t.Fatal(err)
	}
	known, err := h.gw.media.Put(mediaTestPNG(t, 9, 9), "", false)
	if err != nil {
		t.Fatal(err)
	}
	h.write("root", `{"type":"stack","children":[
	  {"type":"image","url":"%[1]s/gone.png","alt":"Cover of Glass Harbor"},
	  {"type":"image","url":"%[1]s/gone-too.png"},
	  {"type":"image","path":"%[2]s","alt":"A file"},
	  {"type":"image","media":"%[3]s","media_type":"image/png"},
	  {"type":"image","url":"%[1]s/b.png"},
	  {"type":"text","value":"Glass Harbor"}]}`, h.srv.URL, secret, known.ID)
	h.draw()
	if p := h.gw.pluginTileProblems(); len(p) != 0 {
		t.Fatalf("a missing picture made the tile an error: %v", p)
	}
	got := h.stored(acmeToday)
	b, _ := h.gw.media.Stat(media.IDOf(mediaTestPNG(t, 6, 6)))
	want := `{"children":[` +
		`{"style":"caption","type":"text","value":"Cover of Glass Harbor"},` +
		`{"style":"caption","type":"text","value":"A file"},` +
		`{"h":6,"media":"` + b.ID + `","media_type":"image/png","type":"image","url":"` + h.srv.URL + `/b.png","w":6},` +
		`{"type":"text","value":"Glass Harbor"}],"type":"stack"}`
	if got != want {
		t.Fatalf("stored tile =\n%s\nwant\n%s", got, want)
	}
	if _, err := h.gw.media.Stat(media.IDOf(mediaTestPNG(t, 4, 4))); err == nil {
		t.Fatal("a file the plugin named by path was stored")
	}

	// Not asked again at the next redraws; asked again a minute on.
	now := time.Now()
	h.gw.pluginTiles.images.now = func() time.Time { return now }
	h.draw()
	h.draw()
	if n := h.asked("/gone.png"); n != 1 {
		t.Fatalf("a failed address was fetched %d times", n)
	}
	now = now.Add(pluginImageRetry + time.Second)
	h.draw()
	if n := h.asked("/gone.png"); n != 2 {
		t.Fatalf("a failed address was fetched %d times after the wait", n)
	}
	if n := h.asked("/b.png"); n != 1 {
		t.Fatalf("the good cover was fetched %d times", n)
	}
}

// A sheet's pictures are resolved like a tile's, and kept by a sweep
// while the sheet is open.
func TestPluginSheetImages(t *testing.T) {
	h := newPictureHarness(t)
	h.write("root", `{"type":"list","id":"rooms","items":[{"id":"kitchen","title":"Kitchen","sheet":{"view":"room","args":{"room":"Kitchen"}}}]}`)
	h.write("sheet", `{"type":"stack","children":[{"type":"image","url":"%s/b.png","alt":"Cover"},{"type":"image","url":"%s/gone.png"}]}`, h.srv.URL, h.srv.URL)
	h.draw()
	drain(h.owner)
	h.gw.handleSurfaceSheetOpen(context.Background(), h.owner, &protocol.SurfaceSheetOpen{
		Scope: "home", WidgetID: acmeToday, NodeID: "rooms", ItemID: "kitchen", RequestID: "open",
	})
	res := nextOfType(t, h.owner, string(protocol.TypeSurfaceSheet))
	if ok, _ := res["ok"].(bool); !ok {
		t.Fatalf("open = %v", res)
	}
	id := media.IDOf(mediaTestPNG(t, 6, 6))
	raw, _ := json.Marshal(res["widget"])
	if !strings.Contains(string(raw), `"media":"`+id+`"`) || strings.Contains(string(raw), "gone.png") {
		t.Fatalf("the sheet was sent as %s", raw)
	}
	ids, err := h.hub.HomeMediaIDsErr()
	if err != nil || len(ids) != 1 || ids[0] != id {
		t.Fatalf("media ids with the sheet open = %v, %v", ids, err)
	}
}

func TestPluginImageCache(t *testing.T) {
	now := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	c := &pluginImageCache{now: func() time.Time { return now }}
	for i := 0; i < pluginImageCacheMax+10; i++ {
		c.put(fmt.Sprintf("https://covers.example.com/%d.jpg", i), pluginImageEntry{ref: surface.ImageRef{ID: fmt.Sprint(i)}})
		now = now.Add(time.Second)
	}
	if len(c.entries) != pluginImageCacheMax {
		t.Fatalf("%d entries, want %d", len(c.entries), pluginImageCacheMax)
	}
	if _, ok := c.get("https://covers.example.com/9.jpg"); ok {
		t.Error("the oldest entries were kept")
	}
	if e, ok := c.get("https://covers.example.com/10.jpg"); !ok || e.ref.ID != "10" {
		t.Errorf("entry 10 = %+v, %v", e, ok)
	}
	// A failure counts for a minute, a picture for a day.
	c.put("https://covers.example.com/missing.jpg", pluginImageEntry{err: "answered 404"})
	c.put("https://covers.example.com/new.jpg", pluginImageEntry{ref: surface.ImageRef{ID: "new"}})
	now = now.Add(pluginImageRetry)
	if _, ok := c.get("https://covers.example.com/missing.jpg"); ok {
		t.Error("a failure outlived its minute")
	}
	if _, ok := c.get("https://covers.example.com/new.jpg"); !ok {
		t.Error("a picture was forgotten after a minute")
	}
	now = now.Add(pluginImageCacheTTL)
	if _, ok := c.get("https://covers.example.com/new.jpg"); ok {
		t.Error("a picture outlived its day")
	}
}

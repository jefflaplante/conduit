package gateway

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// pagesHarness is a gateway with a home screen saved in a real gateway DB,
// delivered to the clients registered on it.
type pagesHarness struct {
	gw    *Gateway
	hub   *surface.Hub
	db    *sql.DB
	store homeStore
}

func newPagesHarness(t *testing.T) *pagesHarness {
	t.Helper()
	gw, _, _ := newTestGatewayWithRouter(t)
	db := openHomeDB(t)
	store := homeStore{db: func() *sql.DB { return db }}
	hub := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	hub.SetHomePersister(store)
	hub.SetRefreshScheduler(nopRefresher{})
	hub.SetHomeDeliverer(gw.deliverHomeOp)
	gw.surface = hub
	return &pagesHarness{gw: gw, hub: hub, db: db, store: store}
}

// connect registers an owner home client, with or without pages.
func (ph *pagesHarness) connect(id string, pages bool) *Client {
	c := newTestWSClient(id)
	c.Send = make(chan []byte, 64)
	c.setSurfaceCapable(true)
	c.setHomeCapable(true)
	c.setHomePagesCapable(pages)
	ph.gw.ws.ClientMu.Lock()
	ph.gw.ws.Clients[c.ID] = c
	ph.gw.ws.ClientMu.Unlock()
	return c
}

// rawFrame returns the next frame sent to c, as sent.
func rawFrame(t *testing.T, c *Client) []byte {
	t.Helper()
	select {
	case data := <-c.Send:
		return data
	default:
		t.Fatal("no frame was sent")
		return nil
	}
}

// legacyFrame is a home surface_op frame exactly as the gateway sent it
// before pages existed, with the frame's own id and timestamp.
func legacyFrame(t *testing.T, got []byte, body string) string {
	t.Helper()
	var head struct {
		ID        string          `json:"id"`
		Timestamp json.RawMessage `json:"timestamp"`
	}
	if err := json.Unmarshal(got, &head); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf(`{"type":"surface_op","id":%q,"timestamp":%s,"session_key":"","scope":"home",%s}`, head.ID, head.Timestamp, body)
}

// A client without surface.home.pages.v1 gets the frames it always got,
// byte for byte; a client with it gets pages, each tile's page and the
// home.pages op. Both share one revision sequence with no gap.
func TestHomePagesCapabilityGating(t *testing.T) {
	ph := newPagesHarness(t)
	legacy := ph.connect("legacy", false)
	paged := ph.connect("paged", true)

	root := surface.Node{"type": "metric", "label": "Now", "value": "12"}
	if _, err := ph.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "note", Title: "Note", Order: 2, Root: root}}); err != nil {
		t.Fatal(err)
	}
	w, _ := ph.hub.HomeWidget("note")
	widgetJSON := `{"id":"note","title":"Note","slot":"home","order":2,"updated_at":"` + w.UpdatedAt + `","root":{"label":"Now","type":"metric","value":"12"}}`
	got := rawFrame(t, legacy)
	if want := legacyFrame(t, got, `"op":"widget.put","rev":1,"widget":`+widgetJSON); string(got) != want {
		t.Fatalf("legacy widget.put:\n got %s\nwant %s", got, want)
	}
	if got := string(rawFrame(t, paged)); !strings.Contains(got, `"order":2,"page":"main","updated_at"`) {
		t.Fatalf("paged widget.put: %s", got)
	}

	ph.gw.sendHomeSnapshot(legacy)
	got = rawFrame(t, legacy)
	if want := legacyFrame(t, got, `"op":"snapshot","rev":1,"widgets":[`+widgetJSON+`]`); string(got) != want {
		t.Fatalf("legacy snapshot:\n got %s\nwant %s", got, want)
	}
	ph.gw.sendHomeSnapshot(paged)
	if got := string(rawFrame(t, paged)); !strings.Contains(got, `"pages":[{"id":"main","name":"Home"}]`) || !strings.Contains(got, `"page":"main"`) {
		t.Fatalf("paged snapshot: %s", got)
	}

	// A new page: home.pages to the paged client, a snapshot at the same
	// revision to the other.
	if _, _, err := ph.hub.SetHomePage("", "Energy", 0); err != nil {
		t.Fatal(err)
	}
	if m := drainClientMessage(t, paged); m["op"] != surface.OpHomePages || m["rev"] != float64(2) || len(m["pages"].([]interface{})) != 2 {
		t.Fatalf("paged got %v", m)
	}
	got = rawFrame(t, legacy)
	if want := legacyFrame(t, got, `"op":"snapshot","rev":2,"widgets":[`+widgetJSON+`]`); string(got) != want {
		t.Fatalf("legacy instead of home.pages:\n got %s\nwant %s", got, want)
	}

	// A tile moved to page 2 is a plain widget.put for the legacy client.
	if _, err := ph.hub.PlaceHome(surface.Placement{ID: "note", Page: "energy", ByUser: true}); err != nil {
		t.Fatal(err)
	}
	if m := drainClientMessage(t, legacy); m["op"] != "widget.put" || m["rev"] != float64(3) {
		t.Fatalf("legacy move = %v", m)
	} else if _, has := m["widget"].(map[string]interface{})["page"]; has {
		t.Fatalf("legacy client was told the page: %v", m)
	}
	if m := drainClientMessage(t, paged); m["widget"].(map[string]interface{})["page"] != "energy" {
		t.Fatalf("paged move = %v", m)
	}

	// The capability needs the home screen: alone it is nothing.
	stray := newTestWSClient("stray")
	stray.setHomePagesCapable(true)
	if stray.HomePagesCapable() {
		t.Fatal("pages without the home screen")
	}
}

// client_hello records the pages capability only beside surface.home.v1,
// and the first home snapshot already has the client's form.
func TestHelloDeclaresHomePages(t *testing.T) {
	ph := newPagesHarness(t)
	for _, tc := range []struct {
		caps  []string
		pages bool
	}{
		{[]string{protocol.CapabilitySurfaceV1, protocol.CapabilitySurfaceHomeV1, protocol.CapabilitySurfaceHomePagesV1}, true},
		{[]string{protocol.CapabilitySurfaceV1, protocol.CapabilitySurfaceHomeV1}, false},
		{[]string{protocol.CapabilitySurfaceV1, protocol.CapabilitySurfaceHomePagesV1}, false},
	} {
		c := newTestWSClient("hello")
		c.Send = make(chan []byte, 64)
		ph.gw.handleClientHello(c, &protocol.ClientHello{Client: "aegis-test", Capabilities: tc.caps})
		if c.HomePagesCapable() != tc.pages {
			t.Fatalf("%v: pages = %v", tc.caps, c.HomePagesCapable())
		}
		if !c.HomeCapable() {
			continue
		}
		snap := nextOfType(t, c, "surface_op")
		if _, has := snap["pages"]; snap["scope"] != "home" || has != tc.pages {
			t.Fatalf("%v: first home frame %v", tc.caps, snap)
		}
	}
}

// surface_place: owner home connections only, an unknown tile or page is
// answered with a snapshot, a built-in tile gets a placement-only entry,
// the tile goes to the end of the target page, and every home client is
// told.
func TestUserPlacesHomeTile(t *testing.T) {
	ph := newPagesHarness(t)
	if _, _, err := ph.hub.SetHomePage("", "Energy", 0); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		if _, err := ph.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{
			ID: id, Page: "energy", Order: 4, Root: surface.Node{"type": "divider"},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	owner := ph.connect("owner", true)
	other := ph.connect("other", true)
	older := ph.connect("older", false)
	place := func(c *Client, scope, id, page string) {
		ph.gw.handleSurfacePlace(c, &protocol.SurfacePlace{Scope: scope, WidgetID: id, Page: page})
	}

	stranger := newTestWSClient("stranger")
	place(stranger, "home", "weather", "energy")
	if m := drainClientMessage(t, stranger); m["type"] != "error_response" {
		t.Fatalf("a non-home client got %v", m)
	}
	place(owner, "session", "weather", "energy")
	place(owner, "home", "not valid!", "energy")
	place(owner, "home", "weather", "Energy") // a name, not an id
	for i := 0; i < 3; i++ {
		if m := drainClientMessage(t, owner); m["type"] != "error_response" {
			t.Fatalf("got %v, want an error", m)
		}
	}
	// Unknown tile, unknown page: a snapshot puts the client right.
	place(owner, "home", "ghost", "energy")
	place(owner, "home", "a", "garage")
	for i := 0; i < 2; i++ {
		if m := drainClientMessage(t, owner); m["op"] != "snapshot" || m["pages"] == nil {
			t.Fatalf("got %v, want a paged home snapshot", m)
		}
	}
	if _, ok := ph.hub.HomeWidget("ghost"); ok {
		t.Fatal("an unknown tile was created")
	}

	// A built-in tile never placed: a placement-only entry at the end.
	place(owner, "home", "weather", "energy")
	for _, c := range []*Client{owner, other} {
		m := drainClientMessage(t, c)
		w, _ := m["widget"].(map[string]interface{})
		if m["op"] != "widget.put" || w["id"] != "weather" || w["page"] != "energy" || w["order"] != float64(5) || w["root"] != nil {
			t.Fatalf("%s got %v", c.ID, m)
		}
		if _, has := w["root"]; !has {
			t.Fatalf("placement-only put has no root key: %v", m)
		}
	}
	if m := drainClientMessage(t, older); m["op"] != "snapshot" {
		t.Fatalf("older client got %v, want a snapshot in place of the placement", m)
	} else {
		for _, w := range m["widgets"].([]interface{}) {
			if w.(map[string]interface{})["id"] == "weather" {
				t.Fatalf("older client was shown the placement: %v", m)
			}
		}
	}
	var root string
	var page sql.NullString
	if err := ph.db.QueryRow(`SELECT root, page FROM surface_home_widgets WHERE id = 'weather'`).Scan(&root, &page); err != nil ||
		root != "null" || page.String != "energy" {
		t.Fatalf("stored placement = %q %+v %v", root, page, err)
	}
	// A saved tile back to page 1, after the client's built-in tiles there
	// (calendar to system, at 20 to 50; weather is on page 2 now).
	place(owner, "home", "b", "main")
	if w, _ := ph.hub.HomeWidget("b"); w.Page != "main" || w.Order != 51 {
		t.Fatalf("b = %+v", w)
	}
	for _, c := range []*Client{owner, other, older} {
		m := drainClientMessage(t, c)
		w, _ := m["widget"].(map[string]interface{})
		if m["op"] != "widget.put" || w["root"] == nil {
			t.Fatalf("%s got %v, want the whole tile with its scene", c.ID, m)
		}
	}
	// Already on that page: nothing changes, but the client is answered.
	place(owner, "home", "b", "main")
	if m := drainClientMessage(t, owner); m["op"] != "snapshot" || m["pages"] == nil {
		t.Fatalf("same-page place answered with %v", m)
	}
	if len(other.Send) != 0 {
		t.Fatal("a same-page place reached another client")
	}

	// A dismiss of a placement (an older client build) keeps it: the
	// sender gets a snapshot, nobody else hears anything.
	ph.gw.handleSurfaceDismiss(owner, &protocol.SurfaceDismiss{Scope: "home", WidgetID: "weather"})
	if m := drainClientMessage(t, owner); m["op"] != "snapshot" {
		t.Fatalf("dismissing a placement answered with %v", m)
	}
	if w, ok := ph.hub.HomeWidget("weather"); !ok || w.Page != "energy" || !w.PlacementOnly() {
		t.Fatalf("weather after a dismiss = %+v", w)
	}
	if len(other.Send) != 0 || len(older.Send) != 0 {
		t.Fatal("a refused dismiss reached other clients")
	}
}

// Pages, tile pages and placements survive a restart; a database with
// tiles from before pages loads as one page with every tile on it.
func TestHomePagesSurviveRestart(t *testing.T) {
	ph := newPagesHarness(t)
	if _, err := ph.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "old", Root: surface.Node{"type": "divider"}}}); err != nil {
		t.Fatal(err)
	}
	fresh := func() *surface.Hub {
		h := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
		h.SetHomePersister(ph.store)
		return h
	}
	// Before any page change: no page rows, one page, the tile on it.
	var n int
	if err := ph.db.QueryRow(`SELECT COUNT(*) FROM surface_home_pages`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("page rows = %d, %v", n, err)
	}
	if pages, err := fresh().HomePages(); err != nil || len(pages) != 1 || pages[0] != surface.DefaultHomePage {
		t.Fatalf("pages of an unpaged install = %+v, %v", pages, err)
	}

	if _, _, err := ph.hub.SetHomePage("", "Energy", 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ph.hub.SetHomePage("", "House", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := ph.hub.PlaceHome(surface.Placement{ID: "calendar", Page: "3", Span: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := ph.hub.PlaceHome(surface.Placement{ID: "old", Page: "Energy"}); err != nil {
		t.Fatal(err)
	}
	again := fresh()
	pages, err := again.HomePages()
	if err != nil || len(pages) != 3 || pages[1].ID != "energy" || pages[2].Name != "House" {
		t.Fatalf("pages after restart = %+v, %v", pages, err)
	}
	if w, ok := again.HomeWidget("calendar"); !ok || !w.PlacementOnly() || w.Page != "house" || w.Span != 2 {
		t.Fatalf("calendar after restart = %+v", w)
	}
	if w, ok := again.HomeWidget("old"); !ok || w.Page != "energy" || w.PlacementOnly() {
		t.Fatalf("old after restart = %+v", w)
	}
	// Refresh reconcile at startup leaves placements alone.
	jobs := &recordingSetRefresher{}
	again.SetRefreshScheduler(jobs)
	if err := again.ReconcileRefresh(); err != nil || len(jobs.set) != 0 {
		t.Fatalf("reconcile scheduled %v, %v", jobs.set, err)
	}
}

type recordingSetRefresher struct{ set []string }

func (r *recordingSetRefresher) SetRefresh(w *surface.Widget, _ string) error {
	r.set = append(r.set, w.ID)
	return nil
}
func (r *recordingSetRefresher) ClearRefresh(string) error { return nil }

// The Display note names the pages only when there are several.
func TestDisplayPromptListsHomePages(t *testing.T) {
	base := attachedDisplays{count: 1, home: true, names: []string{"aegis-macos"}}
	plain := renderDisplayPrompt(base)
	one := base
	one.homePages = []surface.Page{surface.DefaultHomePage}
	if got := renderDisplayPrompt(one); got != plain {
		t.Fatalf("one page changed the note:\n%s", got)
	}
	three := base
	three.homePages = []surface.Page{surface.DefaultHomePage, {ID: "energy", Name: "Energy"}, {ID: "house", Name: "House"}}
	got := renderDisplayPrompt(three)
	if !strings.Contains(got, "- Home screen: available. The Widget tool with slot \"home\" arranges its tiles.\n- Home pages: 1 Home, 2 Energy, 3 House.\n") {
		t.Fatalf("three pages:\n%s", got)
	}
	if strings.Replace(got, "- Home pages: 1 Home, 2 Energy, 3 House.\n", "", 1) != plain {
		t.Fatal("pages changed more than one line")
	}

	// displaysFor reads the pages from the hub for a home client.
	ph := newPagesHarness(t)
	c := ph.connect("watcher", false)
	c.SetSessionKey("sess-a")
	if d := ph.gw.displaysFor("sess-a"); len(d.homePages) != 1 {
		t.Fatalf("pages = %+v", d.homePages)
	}
	if _, _, err := ph.hub.SetHomePage("", "Energy", 0); err != nil {
		t.Fatal(err)
	}
	if d := ph.gw.displaysFor("sess-a"); !strings.Contains(renderDisplayPrompt(d), "- Home pages: 1 Home, 2 Energy.\n") {
		t.Fatalf("note = %s", renderDisplayPrompt(d))
	}
}

package gateway

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// pagesClient is a member's app that declares pages and views.
func pagesClient(ph *pagesHarness, conn, member string, caps ...string) *Client {
	c := newMemberWSClient(conn, member)
	c.Send = make(chan []byte, 256)
	ph.gw.ws.ClientMu.Lock()
	ph.gw.ws.Clients[c.ID] = c
	ph.gw.ws.ClientMu.Unlock()
	ph.gw.handleClientHello(c, &protocol.ClientHello{Client: "aegis-test",
		Capabilities: append([]string{protocol.CapabilitySurfaceV1, protocol.CapabilitySurfaceHomeV1}, caps...)})
	return c
}

func sharesSessionDB(ph *pagesHarness) {
	ph.hub.SetMemberHomePersister(memberHomeStore{db: func() *sql.DB { return ph.gw.sessions.DB() }})
}

// Pages, moves and views over the wire: each person's devices get their
// own and nothing of anybody else's, an app without pages gets the plain
// form, and with home off there is nothing.
func TestMemberPagesAndViewsOverTheWire(t *testing.T) {
	ph := newViewsHarness(t)
	wireMemberHome(ph)
	sharesSessionDB(ph)
	root := enableTestMembers(t, ph.gw, "m_alice", "m_bob", "m_off")
	for _, id := range []string{"m_alice", "m_bob"} {
		setMemberHome(t, root, id, true, nil)
	}
	gw, hub := ph.gw, ph.hub
	both := []string{protocol.CapabilitySurfaceHomePagesV1, protocol.CapabilitySurfaceViewsV1}
	alice := pagesClient(ph, "alice", "m_alice", both...)
	plain := pagesClient(ph, "alice-old", "m_alice")
	bob := pagesClient(ph, "bob", "m_bob", both...)
	off := pagesClient(ph, "off", "m_off", both...)
	owner := ph.connect("owner", true)
	owner.setViewsCapable(true)
	if !alice.HomePagesCapable() || !alice.ViewsCapable() || plain.HomePagesCapable() || plain.ViewsCapable() || off.HomePagesCapable() || off.ViewsCapable() {
		t.Fatal("capabilities are wrong")
	}
	if n := len(framesOfType(drainFrames(t, alice), "surface_views")); n != 1 {
		t.Fatalf("alice got %d lists after hello", n)
	}
	for _, c := range []*Client{plain, bob, off, owner} {
		_ = frames(c)
	}

	if _, _, err := hub.SetMemberHomePage("m_alice", "", "CANARY-GARDEN", 0); err != nil {
		t.Fatal(err)
	}
	pages, _ := hub.MemberHomePages("m_alice")
	garden := pages[1].ID
	if _, err := hub.ApplyMemberHome("m_alice", &surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "tile", Page: garden,
		Root: energyCanvas(), Fields: []surface.Field{{ID: "power"}}}}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(frames(alice), ""); !strings.Contains(got, `"page":"`+garden+`"`) || !strings.Contains(got, "CANARY-GARDEN") || strings.Contains(got, `"fields"`) {
		t.Fatalf("alice: %s", got)
	}
	if got := strings.Join(frames(plain), ""); !strings.Contains(got, `"id":"tile"`) || strings.Contains(got, `"page`) {
		t.Fatalf("an app without pages: %s", got)
	}
	// A drag, and one of a tile that is not hers.
	gw.handleSurfacePlace(alice, &protocol.SurfacePlace{WidgetID: "tile", Page: "main"})
	if got := strings.Join(frames(alice), ""); !strings.Contains(got, `"page":"main"`) {
		t.Fatalf("after a drag: %s", got)
	}
	gw.handleSurfacePlace(alice, &protocol.SurfacePlace{WidgetID: "nope", Page: garden})
	if got := homeFrames(t, frames(alice)); len(got) != 1 || got[0]["op"] != "snapshot" {
		t.Fatalf("a refused drag was not answered: %v", got)
	}
	gw.handleSurfacePlace(off, &protocol.SurfacePlace{WidgetID: "tile", Page: "main"})

	// Views.
	key := map[string]string{}
	for _, id := range []string{"m_alice", "m_bob"} {
		s, err := gw.sessions.GetOrCreatePrincipalSession("principal:"+id, "websocket", id, false)
		if err != nil {
			t.Fatal(err)
		}
		key[id] = s.Key
	}
	if _, err := hub.Apply(key["m_alice"], &surface.Op{Op: surface.OpCanvasSet, Canvas: &surface.Canvas{Root: energyCanvas()}}); err != nil {
		t.Fatal(err)
	}
	views, _ := hub.MemberViews("m_alice")
	if _, _, err := views.SaveCanvasView(key["m_alice"], surface.ViewInput{Name: "canary-view"}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(frames(alice), ""); !strings.Contains(got, "canary-view") {
		t.Fatalf("alice was not told of her view: %s", got)
	}
	gw.handleSurfaceViewShow(alice, &protocol.SurfaceViewShow{Name: "canary-view", SessionKey: key["m_alice"]})
	if got := framesOfType(drainFrames(t, alice), "surface_view_shown"); len(got) != 1 {
		t.Fatal("alice could not open her view")
	}
	gw.handleSurfaceViewShow(bob, &protocol.SurfaceViewShow{Name: "canary-view", SessionKey: key["m_bob"]})
	if got := framesOfType(drainFrames(t, bob), "surface_view_shown"); len(got) != 0 {
		t.Fatal("bob opened alice's view")
	}
	gw.handleSurfaceViewShow(alice, &protocol.SurfaceViewShow{Name: "canary-view", SessionKey: key["m_bob"]})
	if got := framesOfType(drainFrames(t, alice), "surface_view_shown"); len(got) != 0 {
		t.Fatal("alice opened a view in bob's session")
	}

	// The owner's page and view reach no member, and alice's nobody else.
	if _, _, err := hub.SetHomePage("", "OWNER-PAGE", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.Apply("s-owner", &surface.Op{Op: surface.OpCanvasSet, Canvas: &surface.Canvas{Root: energyCanvas()}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := hub.SaveCanvasView("s-owner", surface.ViewInput{Name: "owner-view"}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(frames(owner), ""); !strings.Contains(got, "owner-view") || strings.Contains(strings.ToLower(got), "canary") {
		t.Fatalf("owner: %s", got)
	}
	for name, c := range map[string]*Client{"alice": alice, "plain": plain, "bob": bob, "off": off} {
		got := strings.ToLower(strings.Join(frames(c), ""))
		if strings.Contains(got, "owner-") || (name != "alice" && strings.Contains(got, "canary")) {
			t.Fatalf("%s: %s", name, got)
		}
	}

	// A restart brings pages, place, fields and the view back.
	again := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	ph2 := &pagesHarness{gw: gw, hub: again, db: ph.db, store: ph.store}
	wireMemberHome(ph2)
	sharesSessionDB(ph2)
	op, err := again.MemberHomeListing("m_alice")
	if err != nil || len(op.Pages) != 2 || len(op.Widgets) != 1 || op.Widgets[0].Page != "main" {
		t.Fatalf("after a restart: %+v %v", op, err)
	}
	if w, _ := again.MemberHomeWidget("m_alice", "tile"); len(w.Fields) != 1 || w.Page != garden {
		t.Fatalf("tile after a restart: %+v", w)
	}
	views, _ = again.MemberViews("m_alice")
	if _, ok := views.SavedView("canary-view"); !ok {
		t.Fatal("the view is gone after a restart")
	}
}

// A picture that only a member's saved view shows is kept by the sweep.
func TestMemberViewMediaIsKept(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	_ = gw
	id := strings.Repeat("ab", 32)
	if _, err := store.DB().Exec(`INSERT INTO surface_member_views (principal, name, kind, body) VALUES ('m_alice', 'pic', 'canvas', ?)`,
		`{"name":"pic","kind":"canvas","canvas":{"root":{"type":"image","media":"`+id+`"}}}`); err != nil {
		t.Fatal(err)
	}
	ids, err := savedViewMediaIDs(context.Background(), store.DB())
	if err != nil || len(ids) != 1 || ids[0] != id {
		t.Fatalf("%v %v", ids, err)
	}
}

// A member's layout, rules and sizes reach their own layout devices only;
// a drop into a column is kept, and an app without layouts gets none of it.
func TestMemberLayoutsOverTheWire(t *testing.T) {
	ph := newViewsHarness(t)
	wireMemberHome(ph)
	sharesSessionDB(ph)
	root := enableTestMembers(t, ph.gw, "m_alice", "m_bob")
	for _, id := range []string{"m_alice", "m_bob"} {
		setMemberHome(t, root, id, true, nil)
	}
	both := []string{protocol.CapabilitySurfaceHomePagesV1, protocol.CapabilitySurfaceLayoutV1, protocol.CapabilitySurfaceRichV1}
	alice := pagesClient(ph, "alice", "m_alice", both...)
	plain := pagesClient(ph, "alice-old", "m_alice", protocol.CapabilitySurfaceHomePagesV1)
	bob := pagesClient(ph, "bob", "m_bob", both...)
	owner := ph.connect("owner", true)
	for _, id := range []string{"one", "two"} {
		if _, err := ph.hub.ApplyMemberHome("m_alice", &surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: id, Root: energyCanvas()}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []*Client{alice, plain, bob, owner} {
		_ = frames(c)
	}
	if _, _, err := ph.hub.SetMemberPageLayout("m_alice", "1", &surface.PageLayout{Kind: surface.PageLayoutColumns, Widths: []float64{0.5, 0.5}}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := ph.hub.SetMemberHomeRule("m_alice", []byte(`{"id":"canary","match":[{"id":"one"}],"set":{"max_height":123}}`), 0); err != nil {
		t.Fatal(err)
	}
	ph.gw.handleSurfacePlace(alice, &protocol.SurfacePlace{WidgetID: "two", Page: "main", Column: 2, OrderIDs: []string{"two", "one"}})
	got := strings.Join(frames(alice), "")
	for _, want := range []string{`"kind":"columns"`, `"max_height":123`, `"column":2`, `"overridden":["order","column"]`} {
		if !strings.Contains(got, want) {
			t.Errorf("alice's frames lack %s", want)
		}
	}
	got = strings.Join(frames(plain), "")
	if !strings.Contains(got, `"id":"one"`) || strings.Contains(got, `"max_height"`) || strings.Contains(got, `"kind":"columns"`) || strings.Contains(got, `"overridden"`) {
		t.Errorf("an app without layouts: %s", got)
	}
	if n := len(frames(bob)) + len(frames(owner)); n != 0 {
		t.Errorf("%d frames went to other people", n)
	}
}

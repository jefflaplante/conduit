package gateway

import (
	"database/sql"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"conduit/internal/members"
	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// Multi-user phase 4: members' home screens and shared tiles. Every name,
// id and value is synthetic.

// setMemberHome rewrites member id's home switch and grants in the
// registry (as `conduit member set/grant` in another process would) and
// bumps the file's mtime so the store sees it.
func setMemberHome(t *testing.T, root, id string, home bool, grants *members.HomeGrants) {
	t.Helper()
	f, err := members.Load(members.Path(root))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for i := range f.Members {
		if f.Members[i].ID == id {
			f.Members[i].Limits.Home = home
			f.Members[i].HomeGrants = grants
			found = true
		}
	}
	if !found {
		t.Fatalf("no member %s", id)
	}
	if err := members.Save(members.Path(root), f); err != nil {
		t.Fatal(err)
	}
	bumpRegistry(t, root)
}

var registryBumps int

var updatedAtRe = regexp.MustCompile(`"updated_at":"[^"]*"`)

func bumpRegistry(t *testing.T, root string) {
	t.Helper()
	registryBumps++
	at := time.Now().Add(time.Duration(registryBumps) * time.Second)
	if err := os.Chtimes(members.Path(root), at, at); err != nil {
		t.Fatal(err)
	}
}

// memberHomeClient connects member id's surface client and, when home,
// declares surface.home.v1 the way handleClientHello records it.
func memberHomeClient(gw *Gateway, connID, id string, home bool) *Client {
	c := newMemberWSClient(connID, id)
	c.Send = make(chan []byte, 128)
	c.setSurfaceCapable(true)
	c.setMemberHomeCapable(home && gw.memberHomeOn(c.TurnPrincipal()))
	gw.ws.ClientMu.Lock()
	gw.ws.Clients[c.ID] = c
	gw.ws.ClientMu.Unlock()
	return c
}

// frames drains c and returns every frame sent to it, as sent.
func frames(c *Client) []string {
	var out []string
	for {
		select {
		case raw := <-c.Send:
			out = append(out, string(raw))
		default:
			return out
		}
	}
}

// homeFrames returns the home-scope surface_op frames among fs, decoded.
func homeFrames(t *testing.T, fs []string) []map[string]interface{} {
	t.Helper()
	var out []map[string]interface{}
	for _, f := range fs {
		var m map[string]interface{}
		if err := json.Unmarshal([]byte(f), &m); err != nil {
			t.Fatal(err)
		}
		if m["type"] == "surface_op" && m["scope"] == "home" {
			out = append(out, m)
		}
	}
	return out
}

func wireMemberHome(ph *pagesHarness) {
	ph.hub.SetMemberHomePersister(memberHomeStore{db: func() *sql.DB { return ph.db }})
	ph.hub.SetMemberHomeDeliverer(ph.gw.deliverMemberHome)
	ph.hub.SetSharedNotifier(ph.gw.noteSharedHomeChanged)
	ph.hub.SetMemberHomeGate(ph.gw.memberHomeGate)
	ph.gw.initMemberPages(ph.hub)
}

// The owner's home rows and members' rows share surface_home_widgets: the
// owner's store reads and rewrites only the owner's rows, a member's only
// theirs, and an owner save never deletes a member's tile.
func TestHomeStores_PrincipalRowsAreSeparate(t *testing.T) {
	ph := newPagesHarness(t)
	wireMemberHome(ph)
	root := enableTestMembers(t, ph.gw, "m_ana", "m_bo")
	setMemberHome(t, root, "m_ana", true, nil)
	if _, err := ph.hub.ApplyMemberHome("m_ana", &surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "weather", Title: "Ana weather",
		Root: surface.Node{"type": "text", "value": "CANARY-ANA-TILE"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := ph.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "weather", Title: "Owner weather",
		Root: surface.Node{"type": "text", "value": "CANARY-OWNER-TILE"}}}); err != nil {
		t.Fatal(err)
	}
	owner, err := ph.store.LoadHome()
	if err != nil {
		t.Fatal(err)
	}
	if len(owner) != 1 || owner[0].ID != "weather" || owner[0].Title != "Owner weather" {
		t.Fatalf("owner rows = %+v", owner)
	}
	var principalOf, id string
	if err := ph.db.QueryRow(`SELECT id, principal FROM surface_home_widgets WHERE title = 'Ana weather'`).Scan(&id, &principalOf); err != nil ||
		id != "m_ana:weather" || principalOf != "m_ana" {
		t.Fatalf("member row = %q %q %v", id, principalOf, err)
	}
	// An owner clear keeps the member's tile.
	if _, err := ph.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetClear}); err != nil {
		t.Fatal(err)
	}
	ms := memberHomeStore{db: func() *sql.DB { return ph.db }}
	snap, err := ms.LoadSurface("m_ana")
	if err != nil || snap == nil || len(snap.Widgets) != 1 || snap.Widgets[0].ID != "weather" {
		t.Fatalf("member tiles after the owner's clear = %+v, %v", snap, err)
	}
	if other, err := ms.LoadSurface("m_bo"); err != nil || other != nil {
		t.Fatalf("another member sees %+v %v", other, err)
	}
	for _, bad := range []string{"owner", "system", ""} {
		if _, err := ms.LoadSurface(bad); err == nil {
			t.Errorf("member store opened %q", bad)
		}
		if err := ms.SaveSurface(bad, &surface.Op{}); err == nil {
			t.Errorf("member store wrote %q", bad)
		}
	}
}

// With members whose home is off, and members who never declared a home,
// the owner's home frames are byte-identical to an install without
// members, and the member's connection gets no home frame at all (phase 3).
func TestMemberHome_OffIsPhase3(t *testing.T) {
	put := &surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "w1", Title: "T",
		Root: surface.Node{"type": "metric", "label": "a", "value": "1"}}}
	ownerFrames := func(withMembers bool) []string {
		ph := newPagesHarness(t)
		wireMemberHome(ph)
		legacy := ph.connect("legacy", false)
		paged := ph.connect("paged", true)
		var m *Client
		if withMembers {
			enableTestMembers(t, ph.gw, "m_ana")
			m = memberHomeClient(ph.gw, "member", "m_ana", true) // declared, but home is off
		}
		op := *put
		w := *put.Widget
		op.Widget = &w
		if _, err := ph.hub.ApplyHome(&op); err != nil {
			t.Fatal(err)
		}
		if _, err := ph.hub.ShareHome("w1", false); err != nil {
			t.Fatal(err)
		}
		if m != nil {
			if m.MemberHomeCapable() {
				t.Fatal("member with home off is home capable")
			}
			ph.gw.handleSurfaceSync(m, &protocol.SurfaceSync{Scope: surface.HomeScope})
			if got := frames(m); len(homeFrames(t, got)) != 0 {
				t.Fatalf("member with home off got home frames: %v", got)
			}
		}
		strip := func(fs []string) []string {
			var out []string
			for _, f := range fs {
				var head struct {
					ID string `json:"id"`
				}
				_ = json.Unmarshal([]byte(f), &head)
				f = strings.Replace(f, head.ID, "ID", 1)
				var m map[string]json.RawMessage
				_ = json.Unmarshal([]byte(f), &m)
				delete(m, "timestamp")
				raw, _ := json.Marshal(m)
				// Content timestamps differ between the two runs only by
				// when each ran.
				out = append(out, updatedAtRe.ReplaceAllString(string(raw), `"updated_at":"T"`))
			}
			return out
		}
		return append(strip(frames(legacy)), strip(frames(paged))...)
	}
	without, with := ownerFrames(false), ownerFrames(true)
	if strings.Join(without, "\n") != strings.Join(with, "\n") {
		t.Fatalf("owner frames differ with members:\nwithout %v\nwith    %v", without, with)
	}
}

// A member with home on gets their own tiles and the owner's shared tiles,
// read-only and filtered; the owner's other tiles, pages and refresh
// instructions never reach them; another member's tiles neither.
func TestMemberHome_SnapshotAndSharedTiles(t *testing.T) {
	ph := newPagesHarness(t)
	wireMemberHome(ph)
	root := enableTestMembers(t, ph.gw, "m_ana", "m_bo")
	setMemberHome(t, root, "m_ana", true, nil)
	setMemberHome(t, root, "m_bo", true, nil)
	gw, hub := ph.gw, ph.hub
	if _, err := hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "private", Title: "CANARY-OWNER-PRIVATE",
		Root: surface.Node{"type": "text", "value": "CANARY-OWNER-PRIVATE"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "trash", Title: "Trash day",
		Refresh: &surface.Refresh{Every: "1d", Instructions: "CANARY-OWNER-INSTRUCTIONS"},
		Root: surface.Node{"type": "stack", "children": []interface{}{
			map[string]interface{}{"type": "text", "value": "Monday"},
			map[string]interface{}{"type": "entity", "entity": "light.owner_bedroom", "label": "CANARY-OWNER-LABEL"},
		}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.ApplyMemberHome("m_bo", &surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "bo-tile",
		Root: surface.Node{"type": "text", "value": "CANARY-MEMBER-BO"}}}); err != nil {
		t.Fatal(err)
	}
	ana := memberHomeClient(gw, "ana-conn", "m_ana", true)
	if !ana.MemberHomeCapable() || ana.HomeCapable() || ana.HomePagesCapable() || ana.ViewsCapable() {
		t.Fatalf("member capabilities: memberHome=%v home=%v pages=%v views=%v", ana.MemberHomeCapable(), ana.HomeCapable(), ana.HomePagesCapable(), ana.ViewsCapable())
	}
	if _, err := hub.ShareHome("trash", true); err != nil {
		t.Fatal(err)
	}
	// The share is sent on its own goroutine.
	deadline := time.Now().Add(2 * time.Second)
	var got []map[string]interface{}
	var all []string
	for time.Now().Before(deadline) && len(got) == 0 {
		fs := frames(ana)
		all = append(all, fs...)
		got = homeFrames(t, fs)
		time.Sleep(10 * time.Millisecond)
	}
	if len(got) == 0 {
		t.Fatal("sharing a tile sent the member nothing")
	}
	gw.handleSurfaceSync(ana, &protocol.SurfaceSync{Scope: surface.HomeScope})
	fs := frames(ana)
	all = append(all, fs...)
	snap := homeFrames(t, fs)
	if len(snap) != 1 {
		t.Fatalf("surface_sync home: %v", fs)
	}
	op := snap[0]
	raw, _ := json.Marshal(op)
	if op["op"] != "snapshot" || !strings.Contains(string(raw), `"id":"shared.trash"`) || !strings.Contains(string(raw), `"shared":true`) ||
		!strings.Contains(string(raw), "Monday") || !strings.Contains(string(raw), surface.UnavailableText) {
		t.Fatalf("member snapshot = %s", raw)
	}
	for _, f := range all {
		for _, leak := range []string{"CANARY", "light.owner_bedroom", "refresh", "\"pages\"", "\"page\""} {
			if strings.Contains(f, leak) {
				t.Fatalf("member frame leaks %q: %s", leak, f)
			}
		}
	}
	// The member's own tile, through the hub, reaches every device of
	// theirs and no one else.
	bo := memberHomeClient(gw, "bo-conn", "m_bo", true)
	if _, err := hub.ApplyMemberHome("m_ana", &surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "mine",
		Root: surface.Node{"type": "text", "value": "CANARY-MEMBER-ANA"}}}); err != nil {
		t.Fatal(err)
	}
	if fs := frames(ana); len(homeFrames(t, fs)) != 1 || !strings.Contains(strings.Join(fs, ""), "CANARY-MEMBER-ANA") {
		t.Fatalf("ana's put: %v", fs)
	}
	for _, f := range frames(bo) {
		if strings.Contains(f, "CANARY-MEMBER-ANA") {
			t.Fatalf("another member got ana's tile: %s", f)
		}
	}
	// Owner frames never carry member tiles.
	owner := ph.connect("owner", true)
	ph.gw.sendHomeSnapshot(owner)
	for _, f := range frames(owner) {
		if strings.Contains(f, "CANARY-MEMBER") {
			t.Fatalf("member tile in an owner frame: %s", f)
		}
	}
}

// Low(8), phase 4: a member's home connection sends every home frame
// against the owner's tiles and shared tiles: nothing of the owner's
// changes, and every answer is a refusal or the member's own home.
func TestMemberHome_FramesCannotChangeOwnerHome(t *testing.T) {
	ph := newPagesHarness(t)
	wireMemberHome(ph)
	root := enableTestMembers(t, ph.gw, "m_ana")
	setMemberHome(t, root, "m_ana", true, nil)
	gw, hub := ph.gw, ph.hub
	checklist := surface.Node{"type": "checklist", "items": []interface{}{map[string]interface{}{"id": "milk", "label": "Milk"}}}
	for _, id := range []string{"owner-list", "shared-list"} {
		if _, err := hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: id, Root: checklist}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := hub.ShareHome("shared-list", true); err != nil {
		t.Fatal(err)
	}
	state := func() string {
		snap, _ := hub.HomeSnapshotFor(true)
		raw, _ := json.Marshal(snap)
		return string(raw) + strings.Join(hub.SharedHomeTiles(), ",")
	}
	before := state()
	m := memberHomeClient(gw, "member", "m_ana", true)
	for _, id := range []string{"owner-list", "shared-list", surface.SharedTilePrefix + "shared-list"} {
		gw.handleSurfaceDismiss(m, &protocol.SurfaceDismiss{WidgetID: id})
		gw.handleSurfaceCheck(m, &protocol.SurfaceCheck{WidgetID: id, ItemID: "milk", Done: true})
		gw.handleSurfacePlace(m, &protocol.SurfacePlace{WidgetID: id, Page: "2"})
	}
	if after := state(); after != before {
		t.Fatalf("the owner's home changed:\nbefore %s\nafter  %s", before, after)
	}
	if _, err := hub.ApplyMemberHome("m_ana", &surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "own", Root: checklist}}); err != nil {
		t.Fatal(err)
	}
	gw.handleSurfaceCheck(m, &protocol.SurfaceCheck{WidgetID: "own", ItemID: "milk", Done: true})
	if w, ok := hub.MemberHomeWidget("m_ana", "own"); !ok || !strings.Contains(mustJSONString(t, w.Root), `"done":true`) {
		t.Fatalf("member could not tick their own tile: %+v", w)
	}
	gw.handleSurfaceDismiss(m, &protocol.SurfaceDismiss{WidgetID: "own"})
	if _, ok := hub.MemberHomeWidget("m_ana", "own"); ok {
		t.Fatal("member could not close their own tile")
	}
	// Home switched off: the member's frames, and any write, are refused
	// from then on (review Low 3: the registry is checked on every write).
	if _, err := hub.ApplyMemberHome("m_ana", &surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "own2", Root: checklist}}); err != nil {
		t.Fatal(err)
	}
	setMemberHome(t, root, "m_ana", false, nil)
	if _, err := hub.ApplyMemberHome("m_ana", &surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "own3", Root: checklist}}); err == nil {
		t.Fatal("a write to a member home with home off was accepted")
	}
	_ = frames(m)
	gw.handleSurfaceDismiss(m, &protocol.SurfaceDismiss{WidgetID: "own2"})
	if _, ok := hub.MemberHomeWidget("m_ana", "own2"); !ok {
		t.Fatal("a member with home off closed a tile")
	}
	gw.handleSurfaceSync(m, &protocol.SurfaceSync{Scope: surface.HomeScope})
	snaps := homeFrames(t, frames(m))
	if len(snaps) != 1 {
		t.Fatalf("home off: %v", snaps)
	}
	if snaps[0]["op"] != "snapshot" || snaps[0]["widgets"] != nil {
		t.Fatalf("home off still shows tiles: %v", snaps[0])
	}
}

func mustJSONString(t *testing.T, v interface{}) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// gateway_info for a member: home_screen and entities follow the home
// switch (entities also need home devices and a grant); home off is
// exactly phase 3.
func TestMemberHome_GatewayInfoFeatures(t *testing.T) {
	eh := newEntityHarness(t, true)
	gw := eh.gw
	root := enableTestMembers(t, gw, "m_ana")
	m := newMemberWSClient("c", "m_ana")
	info := func() *protocol.GatewayFeatures {
		var gi protocol.GatewayInfo
		gw.describePrincipal(m, &gi)
		return gi.Features
	}
	if f := info(); f.HomeScreen || f.Entities || f.HomePages || f.SavedViews {
		t.Fatalf("home off: %+v", f)
	}
	setMemberHome(t, root, "m_ana", true, nil)
	if f := info(); !f.HomeScreen || f.Entities || !f.HomePages || !f.SavedViews {
		t.Fatalf("home on, no grants: %+v", f)
	}
	setMemberHome(t, root, "m_ana", true, &members.HomeGrants{Entities: []string{"light.kitchen_ceiling"}})
	if f := info(); !f.HomeScreen || !f.Entities {
		t.Fatalf("home on with a grant: %+v", f)
	}
}

// The Display note of a member's turn: with home off exactly the phase 3
// note; with home on the member's own home line and, with grants, the
// member's device line, never the owner's pages, tools or node types.
func TestMemberDisplayNote(t *testing.T) {
	owner := attachedDisplays{names: []string{"aegis"}, count: 1, home: true, entities: true, homeTool: true,
		homePages: []surface.Page{{ID: "main", Name: "Home"}, {ID: "p2", Name: "CANARY-OWNER-PAGE"}},
		nodes:     []string{"CANARY-OWNER-NODE"}, tools: []string{"CANARY-OWNER-TOOL"}}
	phase3 := renderDisplayPrompt(attachedDisplays{names: owner.names, count: owner.count})
	if got := renderDisplayPrompt(memberDisplays(owner)); got != phase3 {
		t.Fatalf("home off note changed:\n%s\nwant\n%s", got, phase3)
	}
	withHome := owner
	withHome.memberHome = true
	withHome.memberPages = []surface.Page{{ID: "main", Name: "Home"}, {ID: "garden", Name: "Garden"}}
	note := renderDisplayPrompt(memberDisplays(withHome))
	for _, want := range []string{"this user's own tiles", surface.SharedTilePrefix, "only those the owner shared with this user", "this user's approval", "Home pages: 1 Home, 2 Garden"} {
		if !strings.Contains(note, want) {
			t.Errorf("member note lacks %q:\n%s", want, note)
		}
	}
	if strings.Contains(note, "CANARY") || strings.Contains(note, "owner's approval") {
		t.Fatalf("member note leaks the owner's setup:\n%s", note)
	}
	noGrants := withHome
	noGrants.entities = false
	if n := renderDisplayPrompt(memberDisplays(noGrants)); strings.Contains(n, "Home devices") {
		t.Fatalf("no-grant note mentions devices:\n%s", n)
	}
	// The owner's note is unchanged by the member fields.
	if renderDisplayPrompt(owner) != renderDisplayPrompt(attachedDisplays{names: owner.names, count: 1, home: true, entities: true,
		homeTool: true, homePages: owner.homePages, nodes: owner.nodes, tools: owner.tools, memberHome: true}) {
		t.Fatal("memberHome changed the owner's note")
	}
}

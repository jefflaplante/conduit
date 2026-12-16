package surface

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// memPagesPersister keeps pages and tiles like the gateway DB does.
type memPagesPersister struct {
	memPersister
	pages     []Page
	pageSaves int
	pagesErr  error
}

func (m *memPagesPersister) LoadHomePages() ([]Page, error) { return m.pages, m.pagesErr }
func (m *memPagesPersister) SaveHomePages(pages []Page, widgets []*Widget) error {
	m.pageSaves++
	m.pages = append([]Page(nil), pages...)
	return m.SaveHome(widgets)
}

// recorder keeps every change a hub delivers.
type recorder struct{ changes []HomeChange }

func (r *recorder) deliver(ch HomeChange) int {
	r.changes = append(r.changes, ch)
	return 1
}

// ops lists "op@rev" of one form.
func (r *recorder) ops(paged bool) string {
	var out []string
	for _, ch := range r.changes {
		op := ch.Legacy
		if paged {
			op = ch.Paged
		}
		s := op.Op
		if op.Widget != nil {
			s += ":" + op.Widget.ID
			if paged {
				s += "/" + op.Widget.Page
			}
		}
		out = append(out, s+"@"+itoa(op.Rev))
	}
	return strings.Join(out, " ")
}

func itoa(n uint64) string { b, _ := json.Marshal(n); return string(b) }

func newPagedHub(t *testing.T) (*Hub, *memPagesPersister, *recorder) {
	t.Helper()
	p := &memPagesPersister{}
	hub := NewHub(NewStore(DefaultLimits(), 0))
	hub.SetHomePersister(p)
	rec := &recorder{}
	hub.SetHomeDeliverer(rec.deliver)
	return hub, p, rec
}

func pageNames(t *testing.T, hub *Hub) string {
	t.Helper()
	pages, err := hub.HomePages()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, p := range pages {
		out = append(out, p.ID+"="+p.Name)
	}
	return strings.Join(out, ",")
}

// tilePages lists "id:page:order" for every tile, in id order, using the
// paged snapshot (so "" pages show as the first page's id).
func tilePages(t *testing.T, hub *Hub) string {
	t.Helper()
	snap, err := hub.HomeSnapshotFor(true)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, w := range snap.Widgets {
		out = append(out, w.ID+":"+w.Page+":"+itoa(uint64(w.Order)))
	}
	return strings.Join(out, ",")
}

func TestPageNameAndIDRules(t *testing.T) {
	if got := CleanPageName("  Energy\u202e\x00 \t use\n"); got != "Energy use" {
		t.Errorf("clean = %q", got)
	}
	if _, err := checkPageName(" \u200b "); err == nil {
		t.Error("an invisible name was accepted")
	}
	if _, err := checkPageName(strings.Repeat("x", MaxPageNameLen+1)); err == nil {
		t.Error("a 25-character name was accepted")
	}
	if got, err := checkPageName(strings.Repeat("é", MaxPageNameLen)); err != nil || got == "" {
		t.Errorf("24 characters refused: %v", err)
	}
	taken := map[string]bool{"energy": true, "energy-2": true}
	isTaken := func(id string) bool { return taken[id] }
	for name, want := range map[string]string{
		"Energy":                "energy-3",
		"House & Garden!":       "house-garden",
		"2":                     "page-2",
		"★":                     "page",
		strings.Repeat("a", 40): strings.Repeat("a", 32),
	} {
		got := pageIDFromName(name, isTaken)
		if got != want || !ValidPageID(got) {
			t.Errorf("id from %q = %q, want %q", name, got, want)
		}
	}
	long := strings.Repeat("b", 32)
	if got := pageIDFromName(long, func(id string) bool { return id == long }); got != strings.Repeat("b", 30)+"-2" || !ValidPageID(got) {
		t.Errorf("suffix on a full-length id = %q", got)
	}
	for _, bad := range []string{"", "Main", "-x", "a b", strings.Repeat("a", 33)} {
		if ValidPageID(bad) {
			t.Errorf("%q accepted as a page id", bad)
		}
	}
}

// A reference is an id first, then a number, then a name.
func TestResolvePagePrecedence(t *testing.T) {
	pages := []Page{{ID: "main", Name: "Home"}, {ID: "page-2", Name: "3"}, {ID: "house", Name: "2"}}
	cases := map[string]int{
		"main": 0, "page-2": 1, "house": 2, // ids
		"2": 1, "3": 2, " 1 ": 0, // numbers win over names "2" and "3"
		"HOME": 0, "home": 0, // names, case-insensitive
	}
	for ref, want := range cases {
		if got, err := resolvePage(pages, ref); err != nil || got != want {
			t.Errorf("resolve %q = %d, %v; want %d", ref, got, err, want)
		}
	}
	for _, ref := range []string{"4", "0", "-1", "Energy", ""} {
		_, err := resolvePage(pages, ref)
		if err == nil {
			t.Errorf("resolve %q succeeded", ref)
			continue
		}
		if ref != "" && !strings.Contains(err.Error(), "1 Home (main), 2 3 (page-2), 3 2 (house)") {
			t.Errorf("error for %q does not list the pages: %v", ref, err)
		}
	}
}

func TestSanitizeLoadedPages(t *testing.T) {
	got := sanitizePages([]Page{
		{ID: "main", Name: "Home"}, {ID: "BAD", Name: "x"}, {ID: "main", Name: "Again"},
		{ID: "e", Name: "home"}, {ID: "f", Name: " \x00 "}, {ID: "g", Name: strings.Repeat("z", 30)},
	})
	if len(got) != 2 || got[1].ID != "g" || len([]rune(got[1].Name)) != MaxPageNameLen {
		t.Fatalf("sanitized = %+v", got)
	}
	if got := sanitizePages(nil); len(got) != 1 || got[0] != DefaultHomePage {
		t.Fatalf("empty = %+v", got)
	}
	var many []Page
	for i := 0; i < MaxHomePages+3; i++ {
		many = append(many, Page{ID: "p" + itoa(uint64(i)), Name: "P" + itoa(uint64(i))})
	}
	if got := sanitizePages(many); len(got) != MaxHomePages {
		t.Fatalf("kept %d pages", len(got))
	}
	if HomePagesLine([]Page{DefaultHomePage}) != "" {
		t.Error("one page gives a prompt line")
	}
	if got := HomePagesLine([]Page{DefaultHomePage, {ID: "e", Name: "Energy"}}); got != "1 Home, 2 Energy" {
		t.Errorf("line = %q", got)
	}
}

func TestPagesAddRenameMoveAndLimits(t *testing.T) {
	hub, p, rec := newPagedHub(t)
	if got := pageNames(t, hub); got != "main=Home" {
		t.Fatalf("default pages: %q", got)
	}
	if p.pageSaves != 0 {
		t.Fatal("pages saved before anything changed")
	}
	page, res, err := hub.SetHomePage("", "Energy", 0)
	if err != nil || page.ID != "energy" || res.Rev != 1 || res.Delivered != 1 {
		t.Fatalf("add: %+v %+v %v", page, res, err)
	}
	if p.pageSaves != 1 || len(p.pages) != 2 {
		t.Fatalf("saved pages = %+v (%d saves)", p.pages, p.pageSaves)
	}
	if _, _, err := hub.SetHomePage("", "House", 2); err != nil {
		t.Fatal(err)
	}
	if got := pageNames(t, hub); got != "main=Home,house=House,energy=Energy" {
		t.Fatalf("after insert: %q", got)
	}
	if _, _, err := hub.SetHomePage("", "energy", 0); err == nil || !strings.Contains(err.Error(), "already a page name") {
		t.Fatalf("duplicate name: %v", err)
	}
	if _, _, err := hub.SetHomePage("", "Garage", 5); err == nil {
		t.Fatal("position 5 of 4 accepted")
	}
	// Rename and move in one call, by name; then by number.
	if pg, _, err := hub.SetHomePage("energy", "Power", 1); err != nil || pg.Name != "Power" {
		t.Fatalf("rename+move: %+v %v", pg, err)
	}
	if got := pageNames(t, hub); got != "energy=Power,main=Home,house=House" {
		t.Fatalf("after move: %q", got)
	}
	if _, _, err := hub.SetHomePage("3", "Home", 0); err == nil {
		t.Fatal("renamed to another page's name")
	}
	if _, _, err := hub.SetHomePage("3", "", 0); err == nil {
		t.Fatal("a change with neither name nor number was accepted")
	}
	// Same name again: nothing changes, nothing is sent.
	sent := len(rec.changes)
	if _, res, err := hub.SetHomePage("house", "House", 0); err != nil || len(rec.changes) != sent || res.Delivered != 0 {
		t.Fatalf("no-op rename sent %d ops, %v", len(rec.changes)-sent, err)
	}
	for i := 4; i <= MaxHomePages; i++ {
		if _, _, err := hub.SetHomePage("", "Extra "+itoa(uint64(i)), 0); err != nil {
			t.Fatalf("page %d: %v", i, err)
		}
	}
	if _, _, err := hub.SetHomePage("", "One Too Many", 0); err == nil || !strings.Contains(err.Error(), "16 pages") {
		t.Fatalf("page over the limit: %v", err)
	}
	// Every page change was a home.pages op to paged clients and a home
	// snapshot to the others, at the same consecutive revisions; moving a
	// page to the front first pinned the built-in tiles to the old first
	// page (placement-only puts, snapshots for the others).
	pins := 0
	for i, ch := range rec.changes {
		if ch.Legacy.Op != OpSnapshot || ch.Legacy.Pages != nil || ch.Paged.Rev != uint64(i+1) || ch.Legacy.Rev != ch.Paged.Rev {
			t.Fatalf("change %d = %+v / %+v", i, ch.Paged, ch.Legacy)
		}
		switch ch.Paged.Op {
		case OpHomePages:
			if len(ch.Paged.Pages) < 2 {
				t.Fatalf("change %d pages = %+v", i, ch.Paged.Pages)
			}
		case OpWidgetPut:
			if !ch.Paged.Widget.PlacementOnly() || ch.Paged.Widget.Page != "main" {
				t.Fatalf("change %d put %+v", i, ch.Paged.Widget)
			}
			pins++
		default:
			t.Fatalf("change %d op %s", i, ch.Paged.Op)
		}
	}
	if pins != len(HomeBuiltInTiles) {
		t.Fatalf("%d built-in tiles pinned, want %d", pins, len(HomeBuiltInTiles))
	}
}

// A page name can be neither another page's id nor a number: a reference
// would always mean that page, or that position.
func TestPageNameConflicts(t *testing.T) {
	hub, _, _ := newPagedHub(t)
	if _, _, err := hub.SetHomePage("", "Main", 0); err == nil || !strings.Contains(err.Error(), "is the id of page") {
		t.Fatalf("a new page named after page 1's id: %v", err)
	}
	if _, _, err := hub.SetHomePage("", "Energy", 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := hub.SetHomePage("2", "main", 0); err == nil || !strings.Contains(err.Error(), "is the id of page") {
		t.Fatalf("page 2 renamed to page 1's id: %v", err)
	}
	for _, name := range []string{"3", " 12 ", "-1"} {
		if _, _, err := hub.SetHomePage("2", name, 0); err == nil || !strings.Contains(err.Error(), "is a number") {
			t.Fatalf("renamed to %q: %v", name, err)
		}
	}
	// A page may keep (or take) its own id as its name.
	if _, _, err := hub.SetHomePage("2", "energy", 0); err != nil {
		t.Fatalf("own id as name: %v", err)
	}
	if got := pageNames(t, hub); got != "main=Home,energy=energy" {
		t.Fatalf("pages: %q", got)
	}
}

// Removing a page moves its tiles to the end of the first remaining page;
// their puts go out before the page list. The last page stays.
func TestRemovePageMovesTiles(t *testing.T) {
	hub, p, rec := newPagedHub(t)
	if _, _, err := hub.SetHomePage("", "Energy", 0); err != nil {
		t.Fatal(err)
	}
	put := func(id, page string, order int) {
		t.Helper()
		op := homePut(id, nil)
		op.Widget.Page, op.Widget.Order = page, order
		if _, err := hub.ApplyHome(op); err != nil {
			t.Fatalf("put %s: %v", id, err)
		}
	}
	put("a", "", 4)
	put("b", "2", 7) // by number
	put("c", "Energy", 2)
	if _, err := hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: &Widget{ID: "d", Page: "9", Root: Node{"type": "divider"}}}); err == nil ||
		!strings.Contains(err.Error(), "1 Home (main), 2 Energy (energy)") {
		t.Fatalf("unknown page: %v", err)
	}
	if got := tilePages(t, hub); got != "a:main:4,b:energy:7,c:energy:2" {
		t.Fatalf("tiles: %q", got)
	}
	// A plain put keeps the page.
	put("c", "", 2)
	rec.changes = nil

	removed, moved, res, err := hub.RemoveHomePage("energy")
	if err != nil || removed.ID != "energy" || moved != 2 || len(res.Warnings) != 0 {
		t.Fatalf("remove: %+v %d %+v %v", removed, moved, res, err)
	}
	if got := tilePages(t, hub); got != "a:main:4,b:main:52,c:main:51" {
		t.Fatalf("after remove: %q", got)
	}
	if got := rec.ops(true); got != "widget.put:c/main@6 widget.put:b/main@7 home.pages@8" {
		t.Fatalf("paged ops: %q", got)
	}
	if got := rec.ops(false); got != "widget.put:c@6 widget.put:b@7 snapshot@8" {
		t.Fatalf("legacy ops: %q", got)
	}
	if len(p.pages) != 1 || p.saved[1].Page != "main" {
		t.Fatalf("saved: pages %+v tiles %+v", p.pages, p.saved)
	}
	if _, _, _, err := hub.RemoveHomePage("1"); err == nil || !strings.Contains(err.Error(), "last page") {
		t.Fatalf("removing the last page: %v", err)
	}
}

func TestPlaceHome(t *testing.T) {
	hub, p, rec := newPagedHub(t)
	refresher := &fakeRefresher{}
	hub.SetRefreshScheduler(refresher)
	if _, _, err := hub.SetHomePage("", "Energy", 0); err != nil {
		t.Fatal(err)
	}
	op := homePut("a", &Refresh{Every: "1h", Instructions: "x"})
	op.Widget.Page = "energy"
	op.Widget.Order = 5
	if _, err := hub.ApplyHome(op); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.ApplyHome(homePut("b", nil)); err != nil {
		t.Fatal(err)
	}
	sets := refresher.sets
	stamp := func(id string) string { w, _ := hub.HomeWidget(id); return w.UpdatedAt }
	before := stamp("b")
	rec.changes = nil

	// The user moves b to Energy: it goes to the end, content untouched.
	if _, err := hub.PlaceHome(Placement{ID: "b", Page: "energy", ByUser: true}); err != nil {
		t.Fatal(err)
	}
	if got := tilePages(t, hub); got != "a:energy:5,b:energy:6" {
		t.Fatalf("after place: %q", got)
	}
	if put := rec.changes[0].Paged; put.Widget.Root == nil || put.Widget.Root["type"] != "metric" || put.Widget.Title != "T" {
		t.Fatalf("a placed tile with content went out without it: %+v", put.Widget)
	}
	if stamp("b") != before || refresher.sets != sets || len(refresher.cleared) != 0 {
		t.Fatal("placing changed the content stamp or the refresh jobs")
	}
	// Again to the same page: nothing changes, nothing is sent.
	if res, err := hub.PlaceHome(Placement{ID: "b", Page: "energy", ByUser: true}); err != nil || !res.Unchanged || len(rec.changes) != 1 {
		t.Fatalf("same-page place: %v, %d changes", err, len(rec.changes))
	}
	// A user gesture names a page id, not a number or name.
	for _, bad := range []Placement{{ID: "b", Page: "1", ByUser: true}, {ID: "b", Page: "Home", ByUser: true}, {ID: "zz", Page: "main", ByUser: true}} {
		if _, err := hub.PlaceHome(bad); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
	// The agent: by number, explicit order, span; bad span.
	two := 2
	if _, err := hub.PlaceHome(Placement{ID: "a", Page: "1", Order: &two, Span: 3}); err != nil {
		t.Fatal(err)
	}
	if w, _ := hub.HomeWidget("a"); w.Page != "main" || w.Order != 2 || w.Span != 3 || w.Refresh == nil {
		t.Fatalf("a = %+v", w)
	}
	if _, err := hub.PlaceHome(Placement{ID: "a", Span: 5}); err == nil {
		t.Fatal("span 5 accepted")
	}

	// A built-in tile never put gets a placement-only entry.
	rec.changes = nil
	res, err := hub.PlaceHome(Placement{ID: "weather", Page: "Energy"})
	if err != nil || res.Delivered != 1 {
		t.Fatalf("place built-in: %+v %v", res, err)
	}
	w, ok := hub.HomeWidget("weather")
	if !ok || !w.PlacementOnly() || w.Page != "energy" || w.Order != 7 || w.Slot != HomeScope || w.UpdatedAt != "" {
		t.Fatalf("weather = %+v", w)
	}
	ch := rec.changes[0]
	if ch.Paged.Op != OpWidgetPut || ch.Paged.Widget.Root != nil || ch.Legacy.Op != OpSnapshot || ch.Legacy.Rev != ch.Paged.Rev {
		t.Fatalf("change = %+v / %+v", ch.Paged, ch.Legacy)
	}
	for _, lw := range ch.Legacy.Widgets {
		if lw.PlacementOnly() || lw.Page != "" {
			t.Fatalf("legacy snapshot carries %+v", lw)
		}
	}
	// A built-in tile placed nowhere new records nothing.
	if _, err := hub.PlaceHome(Placement{ID: "news"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := hub.HomeWidget("news"); ok {
		t.Fatal("an empty placement was recorded")
	}

	// Placement-only entries are never refreshed, shown or ticked.
	if refresher.sets != sets || len(refresher.cleared) != 0 {
		t.Fatal("a placement touched the refresh jobs")
	}
	if ids, _ := hub.HomeShownEntities(); len(ids) != 0 {
		t.Fatalf("shown entities = %v", ids)
	}
	if refs := hub.HomeSourceRefs(); len(refs.IDs) != 0 || len(hub.HomeMediaIDs()) != 0 || hub.HomeHasAction("x") {
		t.Fatal("a placement-only entry contributed sources, media or actions")
	}
	if b, _ := hub.HomeActionMQTT("x"); b != nil {
		t.Fatal("a placement-only entry has an MQTT action")
	}
	if _, _, err := hub.CheckHome("weather", "x", true); err == nil {
		t.Fatal("ticked a placement-only entry")
	}
	if _, err := hub.ApplyHome(&Op{Op: OpWidgetPatch, WidgetID: "weather", NodeID: "x", Node: Node{"type": "divider"}}); err == nil {
		t.Fatal("patched a placement-only entry")
	}
	if err := hub.ReconcileRefresh(); err != nil || len(refresher.set) != 1 || refresher.set["a"] == "" {
		t.Fatalf("reconcile: %v, jobs %v", err, refresher.set)
	}

	// It survives a restart, with the pages.
	again := NewHub(NewStore(DefaultLimits(), 0))
	again.SetHomePersister(p)
	if got := tilePages(t, again); got != "a:main:2,b:energy:6,weather:energy:7" {
		t.Fatalf("after restart: %q", got)
	}
	if got := pageNames(t, again); got != "main=Home,energy=Energy" {
		t.Fatalf("pages after restart: %q", got)
	}
	if w, _ := again.HomeWidget("weather"); !w.PlacementOnly() {
		t.Fatal("the placement came back with a scene")
	}

	// Putting a scene on it keeps its page; removing it is a snapshot for
	// legacy clients (they never saw it).
	if _, err := hub.ApplyHome(homePut("weather", nil)); err != nil {
		t.Fatal(err)
	}
	if w, _ := hub.HomeWidget("weather"); w.Page != "energy" || w.PlacementOnly() {
		t.Fatalf("weather after put = %+v", w)
	}
	if _, err := hub.PlaceHome(Placement{ID: "calendar", Page: "2"}); err != nil {
		t.Fatal(err)
	}
	rec.changes = nil
	// A dismiss does not delete a placement: the tile would jump back to
	// page 1 on every device.
	if _, _, err := hub.DismissHome("calendar"); err == nil || len(rec.changes) != 0 {
		t.Fatalf("dismiss placement: %v, %d changes", err, len(rec.changes))
	}
	if w, ok := hub.HomeWidget("calendar"); !ok || w.Page != "energy" {
		t.Fatalf("calendar after dismiss = %+v", w)
	}
	// The agent's remove does delete it; older clients get a snapshot.
	if _, err := hub.ApplyHome(&Op{Op: OpWidgetRemove, WidgetID: "calendar"}); err != nil {
		t.Fatal(err)
	}
	if got := rec.ops(false); !strings.HasPrefix(got, "snapshot@") {
		t.Fatalf("legacy got %q for removing a placement", got)
	}
	if got := rec.ops(true); !strings.HasPrefix(got, "widget.remove@") {
		t.Fatalf("paged got %q", got)
	}
}

// A saved row with no scene is kept only for a built-in tile id; any other
// is dropped at load, and the gateway is told once.
func TestLoadDropsSceneLessCustomRows(t *testing.T) {
	p := &memPagesPersister{}
	p.saved = []*Widget{{ID: "weather", Page: "main"}, {ID: "ghost"}, {ID: "ok", Root: Node{"type": "divider"}}}
	hub := NewHub(NewStore(DefaultLimits(), 0))
	hub.SetHomePersister(p)
	var told [][]string
	hub.SetHomeLoadWarner(func(ids []string) { told = append(told, ids) })
	if got := tilePages(t, hub); got != "ok:main:0,weather:main:0" {
		t.Fatalf("loaded: %q", got)
	}
	_, _ = hub.HomePages()
	if len(told) != 1 || strings.Join(told[0], ",") != "ghost" {
		t.Fatalf("warned %v", told)
	}
}

func TestLegacyClientSeesNoRevisionGap(t *testing.T) {
	hub, _, rec := newPagedHub(t)
	steps := []func() error{
		func() error { _, err := hub.ApplyHome(homePut("a", nil)); return err },
		func() error { _, _, err := hub.SetHomePage("", "Energy", 0); return err },
		func() error { _, err := hub.PlaceHome(Placement{ID: "weather", Page: "2"}); return err },
		func() error { _, err := hub.PlaceHome(Placement{ID: "a", Page: "energy", ByUser: true}); return err },
		func() error { _, _, _, err := hub.RemoveHomePage("2"); return err },
		func() error { _, err := hub.ApplyHome(&Op{Op: OpWidgetRemove, WidgetID: "weather"}); return err },
		func() error { _, err := hub.ApplyHome(&Op{Op: OpWidgetClear}); return err },
	}
	for i, step := range steps {
		if err := step(); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	for i, ch := range rec.changes {
		if ch.Legacy.Rev != uint64(i+1) || ch.Paged.Rev != ch.Legacy.Rev {
			t.Fatalf("change %d: legacy rev %d, paged rev %d", i, ch.Legacy.Rev, ch.Paged.Rev)
		}
		if ch.Legacy.Op == OpHomePages || ch.Legacy.Pages != nil {
			t.Fatalf("legacy change %d = %+v", i, ch.Legacy)
		}
	}
}

// With no pages made, the frames for clients without pages are what they
// were before pages existed, byte for byte.
func TestLegacyFormIsUnchanged(t *testing.T) {
	hub, _, rec := newPagedHub(t)
	if _, err := hub.ApplyHome(homePut("a", nil)); err != nil {
		t.Fatal(err)
	}
	w, _ := hub.HomeWidget("a")
	want := `{"op":"widget.put","rev":1,"widget":{"id":"a","title":"T","slot":"home","updated_at":"` + w.UpdatedAt +
		`","root":{"label":"a","type":"metric","value":"1"}}}`
	if got, _ := json.Marshal(rec.changes[0].Legacy); string(got) != want {
		t.Fatalf("legacy put:\n got %s\nwant %s", got, want)
	}
	if got, _ := json.Marshal(rec.changes[0].Paged); !strings.Contains(string(got), `"page":"main"`) {
		t.Fatalf("paged put has no page: %s", got)
	}
	snap, _ := hub.HomeSnapshotFor(false)
	wantSnap := `{"op":"snapshot","rev":1,"widgets":[{"id":"a","title":"T","slot":"home","updated_at":"` + w.UpdatedAt +
		`","root":{"label":"a","type":"metric","value":"1"}}]}`
	if got, _ := json.Marshal(snap); string(got) != wantSnap {
		t.Fatalf("legacy snapshot:\n got %s\nwant %s", got, wantSnap)
	}
	paged, _ := hub.HomeSnapshotFor(true)
	if got, _ := json.Marshal(paged); !strings.Contains(string(got), `"pages":[{"id":"main","name":"Home"}]`) {
		t.Fatalf("paged snapshot: %s", got)
	}
	empty := NewHub(NewStore(DefaultLimits(), 0))
	if got, _ := json.Marshal(mustSnap(t, empty, false)); string(got) != `{"op":"snapshot","rev":0}` {
		t.Fatalf("empty legacy snapshot: %s", got)
	}
	if got, _ := json.Marshal(mustSnap(t, empty, true)); string(got) != `{"op":"snapshot","rev":0,"pages":[{"id":"main","name":"Home"}]}` {
		t.Fatalf("empty paged snapshot: %s", got)
	}
}

// widget.patch, widget.remove and widget.clear reach a client without
// pages exactly as before. The expected bytes were captured from what
// origin/main (cac2980) delivers for the same ops, not written by hand.
func TestLegacyPatchRemoveClearUnchanged(t *testing.T) {
	hub, _, rec := newPagedHub(t)
	if _, _, err := hub.SetHomePage("", "Energy", 0); err != nil {
		t.Fatal(err)
	}
	rec.changes = nil
	steps := []*Op{
		{Op: OpWidgetPut, Widget: &Widget{ID: "note", Title: "Note", Order: 2, Span: 2, Page: "energy",
			Root: Node{"type": "stack", "children": []interface{}{map[string]interface{}{"type": "metric", "id": "now", "label": "Now", "value": "12"}}}}},
		{Op: OpWidgetPatch, WidgetID: "note", NodeID: "now", Node: Node{"type": "metric", "id": "now", "label": "Now", "value": "13"}},
		{Op: OpWidgetRemove, WidgetID: "note"},
		{Op: OpWidgetClear},
	}
	for _, op := range steps {
		if _, err := hub.ApplyHome(op); err != nil {
			t.Fatal(err)
		}
	}
	// Revisions start one later than on main: the page add took rev 1.
	want := []string{
		`{"op":"widget.patch","rev":3,"widget_id":"note","node_id":"now","node":{"id":"now","label":"Now","type":"metric","value":"13"}}`,
		`{"op":"widget.remove","rev":4,"widget_id":"note"}`,
		`{"op":"widget.clear","rev":5}`,
	}
	for i, w := range want {
		for _, form := range []*Op{rec.changes[i+1].Legacy, rec.changes[i+1].Paged} {
			if got, _ := json.Marshal(form); string(got) != w {
				t.Fatalf("op %d:\n got %s\nwant %s", i, got, w)
			}
		}
	}
}

func mustSnap(t *testing.T, hub *Hub, paged bool) *Op {
	t.Helper()
	snap, err := hub.HomeSnapshotFor(paged)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

// Saved data from before pages, or naming a page that is gone, loads as
// tiles on the first page; a failing page load is retried.
func TestLoadPagesFromStorage(t *testing.T) {
	p := &memPagesPersister{}
	p.saved = []*Widget{
		{ID: "old", Root: Node{"type": "divider"}},
		{ID: "lost", Page: "gone", Root: Node{"type": "divider"}},
		{ID: "kept", Page: "energy", Root: Node{"type": "divider"}},
	}
	p.pages = []Page{{ID: "main", Name: "Home"}, {ID: "energy", Name: "Energy"}}
	p.pagesErr = errors.New("locked")
	hub := NewHub(NewStore(DefaultLimits(), 0))
	hub.SetHomePersister(p)
	if _, err := hub.HomePages(); err == nil {
		t.Fatal("a failed page load was not reported")
	}
	p.pagesErr = nil
	if got := tilePages(t, hub); got != "kept:energy:0,lost:main:0,old:main:0" {
		t.Fatalf("loaded: %q", got)
	}
	// A store that cannot keep pages: the change is shown with a warning.
	plain := NewHub(NewStore(DefaultLimits(), 0))
	plain.SetHomePersister(&memPersister{})
	if _, res, err := plain.SetHomePage("", "Energy", 0); err != nil || len(res.Warnings) != 1 {
		t.Fatalf("plain persister: %+v %v", res, err)
	}
}

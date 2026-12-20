package surface

import (
	"strings"
	"testing"
)

// A client without pages sees one revision sequence with no gaps, whatever
// mix of ops the home screen goes through.
// The end of a page counts tiles with no stored order where the client
// sorts them: built-in tiles at 10 to 50, any other at 1000 (the cap).
func TestEndOfPageUsesClientDefaults(t *testing.T) {
	hub, _, _ := newPagedHub(t)
	if _, _, err := hub.SetHomePage("", "Energy", 0); err != nil {
		t.Fatal(err)
	}
	put := func(id, page string, order int) {
		t.Helper()
		op := homePut(id, nil)
		op.Widget.Page, op.Widget.Order = page, order
		if _, err := hub.ApplyHome(op); err != nil {
			t.Fatal(err)
		}
	}
	put("x", "energy", 0)
	put("y", "main", 7)
	if DefaultHomeOrder("markets") != 30 || DefaultHomeOrder("x") != MaxHomeOrder {
		t.Fatal("default orders differ from the client's")
	}
	// Page 1: the built-in tiles with no widget (10..50) beat y's 7.
	if _, err := hub.PlaceHome(Placement{ID: "weather", Page: "energy", ByUser: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.PlaceHome(Placement{ID: "system", Page: "main", Order: intPtr(3)}); err != nil {
		t.Fatal(err)
	}
	// weather (moved off page 1) and system (stored 3) no longer count at
	// their defaults: the highest left on page 1 is news at 40.
	if _, err := hub.PlaceHome(Placement{ID: "calendar", Page: "energy", ByUser: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.PlaceHome(Placement{ID: "calendar", Page: "main", ByUser: true}); err != nil {
		t.Fatal(err)
	}
	if w, _ := hub.HomeWidget("calendar"); w.Order != 41 {
		t.Fatalf("calendar back on page 1 at %d, want 41", w.Order)
	}
	// Page 2 had x with no stored order (1000): x was renumbered to 10 and
	// weather went after it, then calendar after weather.
	if got := tilePages(t, hub); got != "calendar:main:41,system:main:3,weather:energy:20,x:energy:10,y:main:7" {
		t.Fatalf("tiles: %q", got)
	}
}

// Moves onto a page that holds a tile sorting at the cap renumber that
// page's tiles once, before the moved tile, so no two tiles ever share an
// order; later moves go after them without renumbering.
func TestMovesNeverTie(t *testing.T) {
	hub, _, rec := newPagedHub(t)
	if _, _, err := hub.SetHomePage("", "Energy", 0); err != nil {
		t.Fatal(err)
	}
	put := func(id, page string, order int) {
		t.Helper()
		op := homePut(id, nil)
		op.Widget.Page, op.Widget.Order = page, order
		if _, err := hub.ApplyHome(op); err != nil {
			t.Fatal(err)
		}
	}
	put("x", "energy", 0) // sorts at 1000
	put("y", "energy", 999)
	for _, id := range []string{"a", "b", "c"} {
		put(id, "", 0)
	}
	rec.changes = nil
	for _, id := range []string{"a", "b", "c"} {
		if _, err := hub.PlaceHome(Placement{ID: id, Page: "energy", ByUser: true}); err != nil {
			t.Fatal(err)
		}
	}
	if got := rec.ops(true); got != "widget.put:y/energy@7 widget.put:x/energy@8 widget.put:a/energy@9 widget.put:b/energy@10 widget.put:c/energy@11" {
		t.Fatalf("ops: %q", got)
	}
	snap, _ := hub.HomeSnapshotFor(true)
	var onPage []*Widget
	for _, w := range snap.Widgets {
		if w.Page == "energy" {
			onPage = append(onPage, w)
		}
	}
	sortByHomeOrder(onPage)
	var got []string
	seen := map[int]bool{}
	for _, w := range onPage {
		if seen[w.HomeOrder()] {
			t.Fatalf("order %d shared on page energy", w.HomeOrder())
		}
		seen[w.HomeOrder()] = true
		got = append(got, w.ID+"="+itoa(uint64(w.HomeOrder())))
	}
	if strings.Join(got, ",") != "y=10,x=20,a=30,b=31,c=32" {
		t.Fatalf("page energy: %v", got)
	}
	// The agent's place without order goes to the end too, after them.
	if _, err := hub.PlaceHome(Placement{ID: "weather", Page: "2"}); err != nil {
		t.Fatal(err)
	}
	if w, _ := hub.HomeWidget("weather"); w.Order != 33 {
		t.Fatalf("weather at %d", w.Order)
	}
}

// A home put without an order keeps the tile's order, as it keeps its page
// and width; a put with one sets it.
func TestHomePutKeepsOrder(t *testing.T) {
	hub, _, _ := newPagedHub(t)
	op := homePut("a", nil)
	op.Widget.Order = 7
	if _, err := hub.ApplyHome(op); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.ApplyHome(homePut("a", nil)); err != nil {
		t.Fatal(err)
	}
	if w, _ := hub.HomeWidget("a"); w.Order != 7 {
		t.Fatalf("order after a put without one = %d", w.Order)
	}
	op = homePut("a", nil)
	op.Widget.Order = 3
	if _, err := hub.ApplyHome(op); err != nil {
		t.Fatal(err)
	}
	if w, _ := hub.HomeWidget("a"); w.Order != 3 {
		t.Fatalf("order after a put with 3 = %d", w.Order)
	}
}

// Removing the first page sends its tiles, the built-in tiles with no
// home widget included, to the end of the new first page, sorted as the
// client sorts them: stored order, else the default (built-ins 10..50,
// others 1000), then id.
func TestRemoveFirstPageMovesBuiltInsInClientOrder(t *testing.T) {
	hub, _, rec := newPagedHub(t)
	if _, _, err := hub.SetHomePage("", "Energy", 0); err != nil {
		t.Fatal(err)
	}
	put := func(id, page string, order int) {
		t.Helper()
		op := homePut(id, nil)
		op.Widget.Page, op.Widget.Order = page, order
		if _, err := hub.ApplyHome(op); err != nil {
			t.Fatal(err)
		}
	}
	put("a", "", 0)  // sorts at 1000
	put("b", "", 15) // between weather and calendar
	put("c", "energy", 3)
	rec.changes = nil
	_, moved, _, err := hub.RemoveHomePage("main")
	if err != nil || moved != 2 {
		t.Fatalf("remove: %d %v", moved, err)
	}
	want := "a:energy:10,b:energy:5,c:energy:3,calendar:energy:6,markets:energy:7,news:energy:8,system:energy:9,weather:energy:4"
	if got := tilePages(t, hub); got != want {
		t.Fatalf("after removing the first page:\n got %q\nwant %q", got, want)
	}
	if got := rec.ops(true); got != "widget.put:weather/energy@5 widget.put:b/energy@6 widget.put:calendar/energy@7 widget.put:markets/energy@8 "+
		"widget.put:news/energy@9 widget.put:system/energy@10 widget.put:a/energy@11 home.pages@12" {
		t.Fatalf("ops: %q", got)
	}
}

// When another page becomes the first, every tile stays where it was:
// saved tiles with no page recorded get the old first page recorded
// (storage only), and the client's built-in tiles with no home widget get
// placement-only entries there at their default orders, sent before the
// page list. Inserting a page at 1 and moving a page to 1 do the same.
func TestFirstPageChangeKeepsEveryTile(t *testing.T) {
	for name, change := range map[string]func(*Hub) error{
		"insert at 1": func(h *Hub) error { _, _, err := h.SetHomePage("", "Energy", 1); return err },
		"move to 1": func(h *Hub) error {
			if _, _, err := h.SetHomePage("", "Energy", 0); err != nil {
				return err
			}
			_, _, err := h.SetHomePage("energy", "", 1)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			hub, p, rec := newPagedHub(t)
			if _, err := hub.ApplyHome(homePut("a", nil)); err != nil {
				t.Fatal(err)
			}
			if w, _ := hub.HomeWidget("a"); w.Page != "" {
				t.Fatalf("a new tile recorded page %q", w.Page)
			}
			if err := change(hub); err != nil {
				t.Fatal(err)
			}
			if got := pageNames(t, hub); !strings.HasPrefix(got, "energy=Energy,main=Home") {
				t.Fatalf("pages: %q", got)
			}
			want := "a:main:0,calendar:main:20,markets:main:30,news:main:40,system:main:50,weather:main:10"
			if got := tilePages(t, hub); got != want {
				t.Fatalf("tiles followed the new first page: %q", got)
			}
			// The last five changes before home.pages pin the built-ins, in
			// the client's order; a is not sent (its page did not change).
			n := len(rec.changes)
			var tail []string
			for _, ch := range rec.changes[n-6:] {
				s := ch.Paged.Op
				if ch.Paged.Widget != nil {
					s += ":" + ch.Paged.Widget.ID
				}
				tail = append(tail, s)
			}
			if got := strings.Join(tail, " "); got != "widget.put:weather widget.put:calendar widget.put:markets widget.put:news widget.put:system home.pages" {
				t.Fatalf("ops: %q", got)
			}
			for _, w := range p.saved {
				if w.Page != "main" {
					t.Fatalf("saved %s on page %q", w.ID, w.Page)
				}
			}
			// Built-in tiles that already have a widget are not pinned again.
			if _, _, err := hub.SetHomePage("main", "", 1); err != nil {
				t.Fatal(err)
			}
			if got := tilePages(t, hub); got != want {
				t.Fatalf("after moving Home back to the front: %q", got)
			}
		})
	}
}

func intPtr(n int) *int { return &n }

func TestAddableTileSortsAfterBuiltIns(t *testing.T) {
	if got := DefaultHomeOrder("ridgeline"); got != 60 {
		t.Fatalf("DefaultHomeOrder(ridgeline) = %d, want 60", got)
	}
	if !IsHomeBuiltIn("ridgeline") {
		t.Fatal("ridgeline should be a client-drawn tile the gateway may place")
	}
}

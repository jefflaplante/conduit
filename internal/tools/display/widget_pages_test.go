package display

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"conduit/internal/approval"
	"conduit/internal/principal"
	"conduit/internal/surface"
)

// The home-page actions of the Widget tool: pages, page_set, page_remove,
// put with page, place, and list showing pages.
func TestWidgetHomePages(t *testing.T) {
	_, widget, hub := newTools(t)
	ctx := ownerCtx()
	run := func(args map[string]interface{}) (bool, string) {
		t.Helper()
		res, err := widget.Execute(ctx, args)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Success {
			return false, res.Error
		}
		return true, res.Content
	}

	ok, out := run(map[string]interface{}{"action": "pages"})
	if !ok || !strings.Contains(out, `"pages":[{"number":1,"id":"main","name":"Home","tiles":[]}]`) {
		t.Fatalf("pages = %v %s", ok, out)
	}
	if ok, out := run(map[string]interface{}{"action": "page_set", "name": "Energy"}); !ok || !strings.Contains(out, "Page Energy (energy) added") ||
		!strings.Contains(out, "2 Energy (energy)") {
		t.Fatalf("add: %v %s", ok, out)
	}
	if ok, out := run(map[string]interface{}{"action": "page_set", "name": "House", "number": float64(2)}); !ok {
		t.Fatalf("insert: %s", out)
	}
	if ok, out := run(map[string]interface{}{"action": "page_set", "page": "House", "name": "Garden"}); !ok || !strings.Contains(out, "Page Garden (house) saved") {
		t.Fatalf("rename: %v %s", ok, out)
	}

	// put with a page number (as a JSON number) and a name.
	if ok, out := run(map[string]interface{}{"action": "put", "slot": "home", "id": "power", "page": float64(3),
		"root": map[string]interface{}{"type": "divider"}}); !ok {
		t.Fatalf("put on page 3: %s", out)
	}
	if w, _ := hub.HomeWidget("power"); w.Page != "energy" {
		t.Fatalf("power page = %q", w.Page)
	}
	if ok, out := run(map[string]interface{}{"action": "put", "slot": "home", "id": "x", "page": "Garage",
		"root": map[string]interface{}{"type": "divider"}}); ok || !strings.Contains(out, "1 Home (main), 2 Garden (house), 3 Energy (energy)") {
		t.Fatalf("unknown page: %v %s", ok, out)
	}
	if ok, _ := run(map[string]interface{}{"action": "put", "id": "dock", "page": "2", "root": map[string]interface{}{"type": "divider"}}); ok {
		t.Fatal("page accepted on a conversation widget")
	}

	// place: a built-in tile, then nothing to do, then a bad id.
	if ok, out := run(map[string]interface{}{"action": "place", "id": "weather", "page": "Garden", "span": float64(2)}); !ok ||
		!strings.Contains(out, "page 2, Garden") {
		t.Fatalf("place weather: %v %s", ok, out)
	}
	if w, ok := hub.HomeWidget("weather"); !ok || !w.PlacementOnly() || w.Span != 2 {
		t.Fatalf("weather = %+v", w)
	}
	if ok, _ := run(map[string]interface{}{"action": "place", "id": "weather"}); ok {
		t.Fatal("place with nothing to change was accepted")
	}
	if ok, out := run(map[string]interface{}{"action": "place", "id": "weather", "page": "2"}); !ok || !strings.Contains(out, "already there") || strings.Contains(out, "Saved") {
		t.Fatalf("place where it is: %v %s", ok, out)
	}
	if ok, out := run(map[string]interface{}{"action": "place", "id": "nope", "page": "1"}); ok || !strings.Contains(out, "pages are") {
		t.Fatalf("place unknown tile: %v %s", ok, out)
	}

	// list shows each tile's page; pages shows the tiles per page.
	ok, out = run(map[string]interface{}{"action": "list"})
	if !ok {
		t.Fatal(out)
	}
	var listed struct {
		Home []struct {
			ID            string `json:"id"`
			Page          string `json:"page"`
			PageNumber    int    `json:"page_number"`
			PageName      string `json:"page_name"`
			PlacementOnly bool   `json:"placement_only"`
		} `json:"home"`
		Pages []homePageEntry `json:"home_pages"`
	}
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		t.Fatalf("list: %v\n%s", err, out)
	}
	byID := map[string]int{}
	for i, h := range listed.Home {
		byID[h.ID] = i
	}
	if h := listed.Home[byID["weather"]]; h.PageNumber != 2 || h.PageName != "Garden" || !h.PlacementOnly || h.Page != "house" {
		t.Fatalf("weather listed as %+v", h)
	}
	if h := listed.Home[byID["power"]]; h.PageNumber != 3 || h.PlacementOnly {
		t.Fatalf("power listed as %+v", h)
	}
	if len(listed.Pages) != 3 || strings.Join(listed.Pages[2].Tiles, ",") != "power" {
		t.Fatalf("pages in list = %+v", listed.Pages)
	}

	// Tiles are listed per page in the order clients draw them: a tile
	// with no stored order sorts at 1000, after one at order 999.
	for _, args := range []map[string]interface{}{
		{"action": "put", "slot": "home", "id": "late", "page": "3", "order": float64(999), "root": map[string]interface{}{"type": "divider"}},
		{"action": "put", "slot": "home", "id": "power", "root": map[string]interface{}{"type": "divider"}}, // keeps page 3 and order 0
	} {
		if ok, out := run(args); !ok {
			t.Fatal(out)
		}
	}
	if ok, out := run(map[string]interface{}{"action": "pages"}); !ok || !strings.Contains(out, `"name":"Energy","tiles":["late","power"]`) {
		t.Fatalf("pages order: %v %s", ok, out)
	}
	if ok, out := run(map[string]interface{}{"action": "put", "slot": "home", "id": "late", "root": map[string]interface{}{"type": "divider"}}); !ok {
		t.Fatal(out)
	}
	if w, _ := hub.HomeWidget("late"); w.Order != 999 || w.Page != "energy" {
		t.Fatalf("a put without order moved the tile: %+v", w)
	}

	// page_remove: tiles go to page 1; the last page stays.
	if ok, out := run(map[string]interface{}{"action": "page_remove", "page": "3"}); !ok || !strings.Contains(out, "Page Energy removed; 2 tile(s) moved to page 1") {
		t.Fatalf("remove: %v %s", ok, out)
	}
	if w, _ := hub.HomeWidget("power"); w.Page != "main" {
		t.Fatalf("power after remove = %+v", w)
	}
	run(map[string]interface{}{"action": "page_remove", "page": "house"})
	if ok, out := run(map[string]interface{}{"action": "page_remove", "page": "1"}); ok || !strings.Contains(out, "last page") || !strings.Contains(out, "1 Home (main)") {
		t.Fatalf("removing the last page: %v %s", ok, out)
	}
	for i := 2; i <= surface.MaxHomePages; i++ {
		if ok, out := run(map[string]interface{}{"action": "page_set", "name": "P" + strconv.Itoa(i)}); !ok {
			t.Fatalf("page %d: %s", i, out)
		}
	}
	if ok, out := run(map[string]interface{}{"action": "page_set", "name": "One Too Many"}); ok || !strings.Contains(out, "16 pages") || !strings.Contains(out, "16 P16 (p16)") {
		t.Fatalf("page over the limit: %v %s", ok, out)
	}
}

// Changing pages takes the same authority as any home change; reading
// them takes none.
func TestWidgetHomePagesNeedTheOwner(t *testing.T) {
	_, widget, hub := newTools(t)
	for name, ctx := range map[string]context.Context{
		"unknown origin":   sessionCtx(),
		"automation token": approval.WithNonInteractive(sessionCtx(), "websocket_automation"),
	} {
		for _, args := range []map[string]interface{}{
			{"action": "page_set", "name": "Energy"},
			{"action": "page_remove", "page": "1"},
			{"action": "place", "id": "weather", "span": float64(2)},
		} {
			if res, _ := widget.Execute(ctx, args); res.Success {
				t.Errorf("%s: %v succeeded", name, args["action"])
			}
		}
		if res, _ := widget.Execute(ctx, map[string]interface{}{"action": "pages"}); !res.Success {
			t.Errorf("%s could not read the pages", name)
		}
	}
	if pages, _ := hub.HomePages(); len(pages) != 1 {
		t.Fatalf("a refused call changed the pages: %+v", pages)
	}
	if _, ok := hub.HomeWidget("weather"); ok {
		t.Fatal("a refused place was recorded")
	}
	cron := principal.With(approval.WithNonInteractive(sessionCtx(), "cron"), principal.Owner)
	if res, _ := widget.Execute(cron, map[string]interface{}{"action": "page_set", "name": "Energy"}); !res.Success {
		t.Fatalf("a scheduled turn was refused: %+v", res)
	}
}

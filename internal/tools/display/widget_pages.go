package display

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"

	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

// The Widget tool's home-page actions: place, pages, page_set and
// page_remove (surface/home_pages*.go). Reading the pages needs nothing;
// every change takes the same authority as any other home change (homeFor).

// pageArg reads a page reference: an id, a name, or a number given as a
// string or a JSON number.
func pageArg(args map[string]interface{}) string {
	switch v := args["page"].(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		if v == math.Trunc(v) && math.Abs(v) < 1e6 {
			return strconv.Itoa(int(v))
		}
		return strconv.FormatFloat(v, 'f', -1, 64)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	}
	return ""
}

// pageFailure is a refused page action; its message always says what the
// pages are.
func (h personHome) pageFailure(errType, msg string) *types.ToolResult {
	if !strings.Contains(msg, "pages are ") {
		pages := h.pages()
		msg += "; " + surface.DescribePages(pages)
	}
	return failure(errType, msg, "Nothing was changed.")
}

func (t *WidgetTool) pageAction(ctx context.Context, action string, args map[string]interface{}) *types.ToolResult {
	// The owner's pages, or a member's own: never each other's.
	h, ok := homeFor(ctx, t.hub, action != "pages")
	if !ok {
		return homeForbidden()
	}
	if action == "pages" {
		return h.pagesResult()
	}
	switch action {
	case "place":
		id := stringArg(args, "id")
		if id == "" {
			return failure("missing_parameter", "id is required for place")
		}
		p := surface.Placement{ID: id, Page: pageArg(args)}
		if _, given := args["order"]; given {
			order := intArg(args, "order")
			p.Order = &order
		}
		if _, given := args["span"]; given {
			p.Span = intArg(args, "span")
			if p.Span < 1 || p.Span > surface.MaxHomeSpan {
				return failure("invalid_parameter", fmt.Sprintf("span must be 1 to %d columns", surface.MaxHomeSpan))
			}
		}
		if p.Page == "" && p.Order == nil && p.Span == 0 {
			return failure("missing_parameter", "place needs page, order or span")
		}
		res, err := h.place(p)
		if err != nil {
			return h.pageFailure("invalid_parameter", err.Error())
		}
		if res.Unchanged {
			return &types.ToolResult{Success: true, Content: "Home tile " + id + " is already there; nothing changed. " + h.whereIs(id)}
		}
		return homeOutcome("Home tile "+id+" placed", res, h.whereIs(id))

	case "page_set":
		ref, name := pageArg(args), stringArg(args, "name")
		page, res, err := h.setPage(ref, name, intArg(args, "number"))
		if err != nil {
			return h.pageFailure("invalid_parameter", err.Error())
		}
		what := "Page " + page.Name + " (" + page.ID + ") saved"
		if ref == "" {
			what = "Page " + page.Name + " (" + page.ID + ") added"
		}
		return homeOutcome(what, res, h.pagesNote())

	default: // page_remove
		ref := pageArg(args)
		if ref == "" {
			return failure("missing_parameter", "page is required for page_remove")
		}
		page, moved, res, err := h.removePage(ref)
		if err != nil {
			return h.pageFailure("invalid_parameter", err.Error())
		}
		what := fmt.Sprintf("Page %s removed; %d tile(s) moved to page 1", page.Name, moved)
		return homeOutcome(what, res, h.pagesNote())
	}
}

// pagesNote is the page list as it is now, for a tool result.
func (h personHome) pagesNote() string {
	pages := h.pages()
	return "The " + surface.DescribePages(pages) + "."
}

// whereIs says which page a home tile is on now.
func (h personHome) whereIs(id string) string {
	home, _, err := h.homeList()
	if err != nil {
		return ""
	}
	for _, e := range home {
		if e.ID == id {
			return fmt.Sprintf("It is on page %d, %s, order %d.", e.PageNumber, e.PageName, e.HomeOrder())
		}
	}
	// A tile the user adds (surface.HomeAddableTiles) is nowhere until
	// added or placed.
	if h.member == "" && slices.Contains(surface.HomeBuiltInTiles, id) {
		return fmt.Sprintf("It is on page 1 at the client's default place (order %d).", surface.DefaultHomeOrder(id))
	}
	return ""
}

// homeListEntry is one home tile as the list action shows it.
// pluginTileNote describes a plugin tile in the home list.
type pluginTileNote struct {
	Plugin string `json:"plugin"`
	View   string `json:"view"`
	Note   string `json:"note"`
}

type homeListEntry struct {
	*surface.Widget
	PageNumber int    `json:"page_number"`
	PageName   string `json:"page_name"`
	// PlacementOnly marks a built-in tile that was only moved: the client
	// draws its own content there.
	PlacementOnly bool `json:"placement_only,omitempty"`
	// Fields are the tile's data nodes (saved views); a refresh patches
	// them with data.
	Fields []surface.Field `json:"fields,omitempty"`
	// SharedWithMembers marks a tile the owner shares with the
	// household's members (phase 4, Widget share).
	SharedWithMembers bool `json:"shared_with_members,omitempty"`
	// Plugin is set on a tile the gateway draws from a plugin's view: its
	// scene is left out (the plugin's text is read through the plugin's
	// own tools, whose results are marked as untrusted) and the tile
	// cannot be written.
	Plugin *pluginTileNote `json:"plugin,omitempty"`
}

// homePageEntry is one page as the list and pages actions show it.
type homePageEntry struct {
	Number int      `json:"number"`
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Tiles  []string `json:"tiles"` // tile ids on the page, in order
	// Layout is how layout clients arrange the page (omitted: the grid).
	Layout *surface.PageLayout `json:"layout,omitempty"`
}

// homeList returns the home tiles with their page, and the pages with
// their tiles.
func (h personHome) homeList() ([]homeListEntry, []homePageEntry, error) {
	snap, err := h.snapshot()
	if err != nil {
		return nil, nil, err
	}
	pages := make([]homePageEntry, len(snap.Pages))
	index := map[string]int{}
	for i, p := range snap.Pages {
		pages[i] = homePageEntry{Number: i + 1, ID: p.ID, Name: p.Name, Tiles: []string{}, Layout: p.Layout}
		index[p.ID] = i
	}
	// In the order clients draw them: stored order, else the default
	// (built-in tiles 10 to 50, any other 1000), then id.
	sorted := append([]*surface.Widget(nil), snap.Widgets...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if a, b := sorted[i].HomeOrder(), sorted[j].HomeOrder(); a != b {
			return a < b
		}
		return sorted[i].ID < sorted[j].ID
	})
	shared := map[string]bool{}
	if h.member == "" {
		for _, id := range h.hub.SharedHomeTiles() {
			shared[id] = true
		}
	}
	home := make([]homeListEntry, 0, len(snap.Widgets))
	for _, w := range snap.Widgets {
		i := index[w.Page]
		entry := homeListEntry{Widget: w, PageNumber: i + 1, PageName: pages[i].Name, PlacementOnly: w.PlacementOnly(), Fields: w.Fields, SharedWithMembers: shared[w.ID]}
		if h.member != "" {
			if own, ok := h.widget(w.ID); ok {
				entry.Fields = own.Fields
				c := *w
				c.Refresh = own.Refresh
				entry.Widget = &c
			}
		}
		// A member may be shown the owner's copy of one (shared.plugin.…).
		if plugin, view, ok := surface.ParsePluginTileID(strings.TrimPrefix(w.ID, surface.SharedTilePrefix)); ok {
			stub := *w
			stub.Root = nil
			entry.Widget = &stub
			entry.Plugin = &pluginTileNote{Plugin: plugin, View: view,
				Note: "drawn by the gateway from the plugin's view and redrawn when it changes; read its content with the " + plugin + "_* tools. You cannot put, patch or remove it; place moves it"}
		}
		home = append(home, entry)
	}
	for _, w := range sorted {
		i := index[w.Page]
		pages[i].Tiles = append(pages[i].Tiles, w.ID)
	}
	return home, pages, nil
}

// pagesResult answers the pages action.
func (h personHome) pagesResult() *types.ToolResult {
	_, pages, err := h.homeList()
	if err != nil {
		return failure("internal", err.Error())
	}
	out := map[string]interface{}{"pages": pages}
	if h.member == "" {
		out["note"] = "Tiles not listed are the client's built-in ones (" + strings.Join(HomeTileIDs, ", ") + ") that were never placed: they are on page 1."
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return failure("internal", "could not encode the page list: "+err.Error())
	}
	return &types.ToolResult{Success: true, Content: string(raw)}
}

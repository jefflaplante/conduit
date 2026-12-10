package surface

import (
	"context"
	"fmt"
	"strings"
)

// Tile and page views, and the fields of home tiles. A tile view keeps one
// home tile (scene, title, width, refresh); a page view keeps every visible
// tile of one home page and the page's name. Showing one puts the tiles
// back through ApplyHome, so the home screen's limits, refresh rules and
// delivery to each kind of client apply unchanged.

// TileTarget says where a tile view is shown. Zero fields keep the
// defaults: the view's own tile id, the tile's page (the first page for a
// new tile) and its order.
type TileTarget struct {
	ID    string
	Page  string // a page reference: id, number or name
	Order *int
}

// tileFieldsFor decides the fields a home tile put stores. given nil keeps
// the fields the tile had whose node is still in root; given non-nil
// replaces them (empty clears them). Each given id must name a node of
// root; its type is taken from the node.
func tileFieldsFor(given []Field, prev *Widget, root Node) ([]Field, error) {
	if given == nil {
		if prev == nil {
			return nil, nil
		}
		var kept []Field
		for _, f := range prev.Fields {
			if n := findNode(root, f.ID); n != nil {
				f.Type, _ = n["type"].(string)
				kept = append(kept, f)
			}
		}
		return kept, nil
	}
	if len(given) > MaxViewFields {
		return nil, verr("widget.fields", "has %d fields, limit is %d", len(given), MaxViewFields)
	}
	var out []Field
	seen := map[string]bool{}
	for i, f := range given {
		path := fmt.Sprintf("widget.fields[%d]", i)
		id := strings.TrimSpace(f.ID)
		if seen[id] {
			return nil, verr(path, "%q is named twice", id)
		}
		seen[id] = true
		n := findNode(root, id)
		if n == nil || id == "" {
			return nil, verr(path, "no node %q in the tile; node ids present: %s", id, strings.Join(sceneIDs(map[string]Node{"": root}, []string{""}, false), ", "))
		}
		note, err := checkViewText(path+".note", f.Note)
		if err != nil {
			return nil, err
		}
		typ, _ := n["type"].(string)
		out = append(out, Field{ID: id, Type: typ, Note: note})
	}
	return out, nil
}

// FieldsFromSpecs turns named fields into Field values for a home put; the
// put fills in each type. nil stays nil (keep the tile's fields).
func FieldsFromSpecs(specs []FieldSpec) []Field {
	if specs == nil {
		return nil
	}
	out := make([]Field, 0, len(specs))
	for _, s := range specs {
		out = append(out, Field{ID: s.ID, Note: s.Note})
	}
	return out
}

// SaveTileView saves home tile tileID as a tile view. Without named fields
// a tile that has fields keeps them; otherwise they are derived.
func (h *Hub) SaveTileView(tileID string, in ViewInput) (*View, string, error) {
	desc, _, err := checkViewInput(in, ViewKindTile)
	if err != nil {
		return nil, "", err
	}
	w, ok := h.HomeWidget(tileID)
	switch {
	case !ok:
		return nil, "", fmt.Errorf("surface: no home tile %q", tileID)
	case w.PlacementOnly():
		return nil, "", fmt.Errorf("surface: home tile %q is a built-in tile drawn by the client; only a tile with a scene can be saved", tileID)
	case w.Hidden:
		return nil, "", fmt.Errorf("surface: home tile %q is hidden; only a shown tile can be saved", tileID)
	}
	root, err := deepCloneNode(w.Root)
	if err != nil {
		return nil, "", err
	}
	scenes := map[string]Node{"": root}
	var fields []Field
	if in.Fields == nil && len(w.Fields) > 0 {
		fields = w.Fields
	} else if fields, err = resolveFields(in.Fields, scenes, []string{""}, false); err != nil {
		return nil, "", err
	}
	v := &View{
		Name: in.Name, Kind: ViewKindTile, Description: desc, Fields: fields,
		Tiles: []*ViewTile{{ID: w.ID, Title: w.Title, Span: w.Span, Refresh: copyRefresh(w.Refresh), Root: root}},
	}
	warning, err := h.storeView(v)
	return v, warning, err
}

func copyRefresh(r *Refresh) *Refresh {
	if r == nil {
		return nil
	}
	c := *r
	return &c
}

// SavePageView saves the visible tiles of a home page (not hidden, not
// dismissed, with a scene) as a page view, with the page's name. Each
// tile's fields are its own when it has them, else derived; their ids are
// "<tile id>/<node id>".
func (h *Hub) SavePageView(pageRef string, in ViewInput) (*View, string, error) {
	desc, _, err := checkViewInput(in, ViewKindPage)
	if err != nil {
		return nil, "", err
	}
	if in.Fields != nil {
		return nil, "", verr("fields", "a page view takes each tile's own fields; set them on the tiles with Widget put fields")
	}
	snap, err := h.HomeSnapshotFor(true)
	if err != nil {
		return nil, "", err
	}
	i, err := resolvePage(snap.Pages, pageRef)
	if err != nil {
		return nil, "", err
	}
	page := snap.Pages[i]
	var tiles []*Widget
	for _, w := range snap.Widgets {
		if w.Page == page.ID && !w.PlacementOnly() && !w.Hidden && !w.Dismissed {
			tiles = append(tiles, w)
		}
	}
	if len(tiles) == 0 {
		return nil, "", fmt.Errorf("surface: page %q has no tiles of its own to save (built-in tiles the client draws are not saved)", page.Name)
	}
	sortByHomeOrder(tiles)
	v := &View{Name: in.Name, Kind: ViewKindPage, Description: desc, PageName: page.Name}
	for _, w := range tiles {
		root, err := deepCloneNode(w.Root)
		if err != nil {
			return nil, "", err
		}
		v.Tiles = append(v.Tiles, &ViewTile{ID: w.ID, Title: w.Title, Order: w.Order, Span: w.Span, Refresh: copyRefresh(w.Refresh), Root: root})
		own := w.Fields
		if len(own) == 0 {
			own = DefaultFields(root, "")
		}
		for _, f := range own {
			f.ID = w.ID + "/" + f.ID
			v.Fields = append(v.Fields, f)
		}
	}
	if len(v.Fields) > MaxViewFields {
		return nil, "", verr("fields", "the page's tiles have %d fields, limit is %d; name fewer fields on the tiles with Widget put fields", len(v.Fields), MaxViewFields)
	}
	warning, err := h.storeView(v)
	return v, warning, err
}

// fieldsOrEmpty makes "no fields" explicit, so a put replaces the fields a
// tile had instead of keeping them.
func fieldsOrEmpty(f []Field) []Field {
	if f == nil {
		return []Field{}
	}
	return f
}

// ShowTileView puts tile view name on the home screen with data merged
// into its fields. With data, the merged scene becomes the view's latest.
func (h *Hub) ShowTileView(ctx context.Context, name string, at TileTarget, data map[string]interface{}) (*Result, *View, string, error) {
	v, err := h.viewForShow(name, ViewKindTile)
	if err != nil {
		return nil, nil, "", err
	}
	if err := h.prepareScenes(ctx, v, data); err != nil {
		return nil, nil, "", err
	}
	t := v.Tiles[0]
	id := at.ID
	if id == "" {
		id = t.ID
	}
	if !ValidID(id) {
		return nil, nil, "", verr("id", "must match [A-Za-z0-9][A-Za-z0-9_.-]{0,63}")
	}
	w := &Widget{
		ID: id, Title: t.Title, Slot: HomeScope, Span: t.Span, Page: at.Page,
		Refresh: copyRefresh(t.Refresh), Root: t.Root, Fields: fieldsOrEmpty(v.Fields),
	}
	if at.Order != nil {
		if *at.Order < -MaxHomeOrder || *at.Order > MaxHomeOrder {
			return nil, nil, "", verr("order", "must be between -1000 and 1000")
		}
		w.Order = *at.Order
	}
	res, err := h.ApplyHome(&Op{Op: OpWidgetPut, Widget: w})
	if err != nil {
		return nil, nil, "", err
	}
	if len(data) > 0 {
		if root, err := deepCloneNode(t.Root); err == nil {
			if warn := h.keepViewData(name, ViewKindTile, func(saved *View) { saved.Tiles[0].Root = root }); warn != "" {
				res.Warnings = append(res.Warnings, warn)
			}
		}
	}
	return res, v, id, nil
}

// ShowPageView puts the tiles of page view name on a home page: the page
// pageRef names, else the page with the view's saved name, made when
// missing. The page's own tiles that the view does not hold are removed
// first (a built-in tile's placement stays). Every change is an ordinary
// home op; the widget limit is checked before anything changes.
func (h *Hub) ShowPageView(ctx context.Context, name, pageRef string, data map[string]interface{}) (*Result, Page, *View, error) {
	v, err := h.viewForShow(name, ViewKindPage)
	if err != nil {
		return nil, Page{}, nil, err
	}
	if err := h.prepareScenes(ctx, v, data); err != nil {
		return nil, Page{}, nil, err
	}
	snap, err := h.HomeSnapshotFor(true)
	if err != nil {
		return nil, Page{}, nil, err
	}
	var target Page
	if pageRef != "" {
		i, err := resolvePage(snap.Pages, pageRef)
		if err != nil {
			return nil, Page{}, nil, err
		}
		target = snap.Pages[i]
	} else {
		for _, p := range snap.Pages {
			if strings.EqualFold(p.Name, v.PageName) {
				target = p
				break
			}
		}
	}

	inView := map[string]bool{}
	for _, t := range v.Tiles {
		inView[t.ID] = true
	}
	stored := map[string]bool{}
	var remove []string
	for _, w := range snap.Widgets {
		stored[w.ID] = true
		if target.ID != "" && w.Page == target.ID && !w.PlacementOnly() && !inView[w.ID] {
			remove = append(remove, w.ID)
		}
	}
	count := len(snap.Widgets) - len(remove)
	for _, t := range v.Tiles {
		if !stored[t.ID] {
			count++
		}
	}
	if count > h.home.store.lim.MaxWidgets {
		return nil, Page{}, nil, fmt.Errorf("surface: showing the view would make %d home tiles, limit is %d; remove some first", count, h.home.store.lim.MaxWidgets)
	}

	total := &Result{}
	merge := func(r *Result) {
		total.Rev = r.Rev
		if r.Delivered > total.Delivered {
			total.Delivered = r.Delivered
		}
		total.Nodes += r.Nodes
		total.Warnings = append(total.Warnings, r.Warnings...)
	}
	if target.ID == "" {
		page, res, err := h.SetHomePage("", v.PageName, 0)
		if err != nil {
			return nil, Page{}, nil, err
		}
		target = page
		merge(res)
	}
	for _, id := range remove {
		res, err := h.ApplyHome(&Op{Op: OpWidgetRemove, WidgetID: id})
		if err != nil {
			return nil, Page{}, nil, fmt.Errorf("surface: tile %s could not be removed, nothing more was changed: %w", id, err)
		}
		merge(res)
	}
	for i, t := range v.Tiles {
		w := &Widget{
			ID: t.ID, Title: t.Title, Slot: HomeScope, Order: t.Order, Span: t.Span, Page: target.ID,
			Refresh: copyRefresh(t.Refresh), Root: t.Root, Fields: fieldsOrEmpty(tileFields(v.Fields, t.ID)),
		}
		res, err := h.ApplyHome(&Op{Op: OpWidgetPut, Widget: w})
		if err != nil {
			return nil, Page{}, nil, fmt.Errorf("surface: tile %s could not be put (%d of %d tiles were): %w", t.ID, i, len(v.Tiles), err)
		}
		merge(res)
	}
	if len(data) > 0 {
		roots := map[string]Node{}
		for _, t := range v.Tiles {
			if c, err := deepCloneNode(t.Root); err == nil {
				roots[t.ID] = c
			}
		}
		warn := h.keepViewData(name, ViewKindPage, func(saved *View) {
			for _, t := range saved.Tiles {
				if r, ok := roots[t.ID]; ok {
					t.Root = r
				}
			}
		})
		if warn != "" {
			total.Warnings = append(total.Warnings, warn)
		}
	}
	return total, target, v, nil
}

// PatchHomeData merges data into the fields of home tile id: only the
// named nodes change, and the tile keeps its title, page, order, width
// and schedule. A tile without fields is refused.
func (h *Hub) PatchHomeData(ctx context.Context, id string, data map[string]interface{}) (*Result, []Field, error) {
	w, ok := h.HomeWidget(id)
	if !ok {
		return nil, nil, fmt.Errorf("surface: no home tile %q", id)
	}
	if w.PlacementOnly() || len(w.Fields) == 0 {
		return nil, nil, fmt.Errorf("surface: home tile %q has no fields; patch a node with node_id and node, or give the tile fields with put", id)
	}
	if len(data) == 0 {
		return nil, nil, verr("data", "is required: {\"<field id>\": {<props to change>}}; fields are: %s", fieldIDs(w.Fields))
	}
	root, err := deepCloneNode(w.Root)
	if err != nil {
		return nil, nil, err
	}
	scenes := map[string]Node{"": root}
	if err := mergeData(scenes, w.Fields, data, false); err != nil {
		return nil, nil, err
	}
	if err := checkMerged(scenes, data, false, h.store.lim); err != nil {
		return nil, nil, err
	}
	if _, err := h.ResolveImages(ctx, root); err != nil {
		return nil, nil, err
	}
	next := *w
	next.Root = root
	res, err := h.applyHome(&Op{Op: OpWidgetPut, Widget: &next}, false)
	if err != nil {
		return nil, nil, err
	}
	return res, w.Fields, nil
}

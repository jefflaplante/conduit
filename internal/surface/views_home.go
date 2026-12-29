package surface

import (
	"context"
	"encoding/json"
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
	// Refresh sets a refresh schedule explicitly (Instructions "" takes
	// the view's). nil: the view's own schedule is set up only when the
	// tile is shown under its saved id, so a copy of a tile under another
	// id never starts a second recurring job by itself.
	Refresh *Refresh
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
	w, ok := h.HomeWidget(tileID)
	return h.views.saveTile(tileID, w, ok, in)
}

// saveTile saves tile w, looked up as tileID (ok: there is one).
func (b *viewBook) saveTile(tileID string, w *Widget, ok bool, in ViewInput) (*View, string, error) {
	desc, err := checkViewInput(in)
	if err != nil {
		return nil, "", err
	}
	switch {
	case !ok:
		return nil, "", fmt.Errorf("surface: no home tile %q", tileID)
	case w.PlacementOnly():
		return nil, "", fmt.Errorf("surface: home tile %q is a built-in tile drawn by the client; only a tile with a scene can be saved", tileID)
	case w.Hidden:
		return nil, "", fmt.Errorf("surface: home tile %q is hidden; only a shown tile can be saved", tileID)
	case IsPluginTile(w.ID):
		return nil, "", fmt.Errorf("surface: home tile %q is drawn from a plugin, which keeps it up to date; it cannot be saved as a view", tileID)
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
	warning, err := b.storeView(v)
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
		// A plugin's tile stays where it is, drawn by the gateway: a view
		// neither saves nor replaces it.
		if w.Page == page.ID && !w.PlacementOnly() && !w.Hidden && !w.Dismissed && !IsPluginTile(w.ID) {
			tiles = append(tiles, w)
		}
	}
	sortByHomeOrder(tiles)
	return h.views.savePage(page, tiles, in)
}

// savePage saves tiles, in their order, as the view of page.
func (b *viewBook) savePage(page Page, tiles []*Widget, in ViewInput) (*View, string, error) {
	desc, err := checkViewInput(in)
	if err != nil {
		return nil, "", err
	}
	if in.Fields != nil {
		return nil, "", verr("fields", "a page view takes each tile's own fields; set them on the tiles with Widget put fields")
	}
	if len(tiles) == 0 {
		return nil, "", fmt.Errorf("surface: page %q has no tiles of its own to save (built-in tiles the client draws are not saved)", page.Name)
	}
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
	warning, err := b.storeView(v)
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
// It returns the id the tile was put under.
func (h *Hub) ShowTileView(ctx context.Context, name string, at TileTarget, data map[string]interface{}) (*Result, *View, string, error) {
	return h.views.showTile(ctx, name, at, data, h.ApplyHome)
}

// showTile is ShowTileView with the home the tile is put on.
func (b *viewBook) showTile(ctx context.Context, name string, at TileTarget, data map[string]interface{}, put func(*Op) (*Result, error)) (*Result, *View, string, error) {
	v, rev, err := b.viewForShow(name, ViewKindTile)
	if err != nil {
		return nil, nil, "", err
	}
	if err := b.prepareScenes(ctx, v, data); err != nil {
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
	var refresh *Refresh
	switch {
	case at.Refresh != nil:
		r := *at.Refresh
		if r.Instructions == "" && t.Refresh != nil {
			r.Instructions = t.Refresh.Instructions
		}
		refresh = &r
	case id == t.ID:
		refresh = copyRefresh(t.Refresh)
	}
	w := &Widget{
		ID: id, Title: t.Title, Slot: HomeScope, Span: t.Span, Page: at.Page,
		Refresh: refresh, Root: t.Root, Fields: fieldsOrEmpty(v.Fields),
	}
	if at.Order != nil {
		if *at.Order < -MaxHomeOrder || *at.Order > MaxHomeOrder {
			return nil, nil, "", verr("order", "must be between -1000 and 1000")
		}
		w.Order = *at.Order
	}
	res, err := put(&Op{Op: OpWidgetPut, Widget: w})
	if err != nil {
		return nil, nil, "", err
	}
	if len(data) > 0 {
		if root, err := deepCloneNode(t.Root); err == nil {
			if warn := b.keepViewData(name, rev, func(saved *View) { saved.Tiles[0].Root = root }); warn != "" {
				res.Warnings = append(res.Warnings, warn)
			}
		}
	}
	return res, v, id, nil
}

// PartialShowError is a page view show that failed after it had changed
// the home screen: what was done stays, and the message says what.
type PartialShowError struct {
	Msg string
}

func (e *PartialShowError) Error() string { return e.Msg }

// ShowPageView puts the tiles of page view name on a home page: the page
// pageRef names, else the page with the view's saved name, made when
// missing. Everything is checked first under the home lock (each tile's
// scene, size, width, order and schedule, the page, the tile limit), so a
// refused show changes nothing. Then the view's tiles are put and, only
// once all of them are, the page's own tiles the view does not hold are
// removed (a built-in tile's placement stays). A failure after the first
// change is a *PartialShowError naming what was done.
func (h *Hub) ShowPageView(ctx context.Context, name, pageRef string, data map[string]interface{}) (*Result, Page, *View, error) {
	return h.views.showPage(ctx, name, pageRef, data, h.putPageView)
}

// showPage is ShowPageView with the home the page is put on.
func (b *viewBook) showPage(ctx context.Context, name, pageRef string, data map[string]interface{}, put func(*View, string) (*Result, Page, error)) (*Result, Page, *View, error) {
	v, rev, err := b.viewForShow(name, ViewKindPage)
	if err != nil {
		return nil, Page{}, nil, err
	}
	// Pictures are imported before the home lock is taken.
	if err := b.prepareScenes(ctx, v, data); err != nil {
		return nil, Page{}, nil, err
	}
	res, page, err := put(v, pageRef)
	if err != nil {
		return res, page, v, err
	}
	if len(data) > 0 {
		roots := map[string]Node{}
		for _, t := range v.Tiles {
			if c, err := deepCloneNode(t.Root); err == nil {
				roots[t.ID] = c
			}
		}
		warn := b.keepViewData(name, rev, func(saved *View) {
			for _, t := range saved.Tiles {
				if r, ok := roots[t.ID]; ok {
					t.Root = r
				}
			}
		})
		if warn != "" {
			res.Warnings = append(res.Warnings, warn)
		}
	}
	return res, page, v, nil
}

// viewPage is the page page view v is shown on: the one pageRef names, else
// the one with the view's name. create: there is none and one can be made.
func viewPage(pages []Page, v *View, pageRef string) (target Page, create bool, err error) {
	if pageRef != "" {
		i, err := resolvePage(pages, pageRef)
		if err != nil {
			return Page{}, false, err
		}
		return pages[i], false, nil
	}
	for _, p := range pages {
		if strings.EqualFold(p.Name, v.PageName) {
			target = p
		}
	}
	if target.ID != "" {
		return target, false, nil
	}
	if len(pages) >= MaxHomePages {
		return Page{}, false, fmt.Errorf("surface: page %q is missing and the home screen already has %d pages; name a page with `page`", v.PageName, MaxHomePages)
	}
	clean, err := checkPageName(v.PageName)
	if err == nil {
		err = nameConflict(pages, clean, "")
	}
	return Page{}, err == nil, err
}

// putPageView is the home part of ShowPageView, under the home lock.
func (h *Hub) putPageView(v *View, pageRef string) (*Result, Page, error) {
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if err := h.loadLocked(); err != nil {
		return nil, Page{}, err
	}
	pages := h.pagesLocked()
	target, create, err := viewPage(pages, v, pageRef)
	if err != nil {
		return nil, Page{}, err
	}

	widgets := make([]*Widget, 0, len(v.Tiles))
	inView := map[string]bool{}
	for _, t := range v.Tiles {
		w := &Widget{
			ID: t.ID, Title: t.Title, Slot: HomeScope, Order: t.Order, Span: t.Span, Page: target.ID,
			Refresh: copyRefresh(t.Refresh), Root: t.Root, Fields: fieldsOrEmpty(tileFields(v.Fields, t.ID)),
		}
		if err := h.checkHomePutLocked(w); err != nil {
			return nil, Page{}, fmt.Errorf("surface: tile %s: %w; nothing was changed", t.ID, err)
		}
		widgets = append(widgets, w)
		inView[t.ID] = true
	}
	current := h.home.store.Snapshot(homeKey).Widgets
	stored := map[string]bool{}
	var remove []string
	for _, w := range current {
		stored[w.ID] = true
		if !create && effectivePage(w, pages) == target.ID && !w.PlacementOnly() && !inView[w.ID] && !IsPluginTile(w.ID) {
			remove = append(remove, w.ID)
		}
	}
	// The view's tiles are put before the page's own are removed, so they
	// must fit beside them.
	count := len(current)
	for _, w := range widgets {
		if !stored[w.ID] {
			count++
		}
	}
	if lim := h.home.store.lim.MaxWidgets; count > lim {
		return nil, Page{}, fmt.Errorf("surface: showing the view needs %d home tiles beside the page's own, limit is %d; remove %d tile(s) first (the page's own tiles are only removed once the view's are in place); nothing was changed", count, lim, count-lim)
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
	if create {
		page, res, err := h.setHomePageLocked("", v.PageName, 0)
		if err != nil {
			return nil, Page{}, fmt.Errorf("surface: page %q could not be made: %w; nothing was changed", v.PageName, err)
		}
		target = page
		merge(res)
	}
	for i, w := range widgets {
		w.Page = target.ID
		res, err := h.applyHomeLocked(&Op{Op: OpWidgetPut, Widget: w}, false)
		if err != nil {
			made := ""
			if create {
				made = fmt.Sprintf("page %s was made, ", target.Name)
			}
			return total, target, &PartialShowError{Msg: fmt.Sprintf(
				"surface: tile %s could not be put: %v; %s%d of %d tiles of the view were put and the page's own tiles were kept",
				w.ID, err, made, i, len(widgets))}
		}
		merge(res)
	}
	for _, id := range remove {
		res, err := h.applyHomeLocked(&Op{Op: OpWidgetRemove, WidgetID: id}, false)
		if err != nil {
			total.Warnings = append(total.Warnings, fmt.Sprintf("tile %s of the page was kept: %v", id, err))
			continue
		}
		merge(res)
	}
	return total, target, nil
}

// checkHomePutLocked checks what a home put of w would refuse, without
// applying it: the scene, the encoded size, order, width and schedule.
func (h *Hub) checkHomePutLocked(w *Widget) error {
	if !ValidID(w.ID) {
		return verr("widget.id", "must match [A-Za-z0-9][A-Za-z0-9_.-]{0,63}")
	}
	if w.Order < -MaxHomeOrder || w.Order > MaxHomeOrder {
		return verr("widget.order", "must be between -1000 and 1000")
	}
	if w.Span < 0 || w.Span > MaxHomeSpan {
		return verr("widget.span", "is %d: a home tile is 1 to %d columns wide", w.Span, MaxHomeSpan)
	}
	if _, err := Validate(w.Root, h.home.store.lim); err != nil {
		return err
	}
	raw, err := json.Marshal(&Op{Op: OpWidgetPut, Widget: w})
	if err != nil {
		return err
	}
	if len(raw) > h.home.store.lim.MaxEncodedSize {
		return fmt.Errorf("the tile is %d bytes, limit is %d", len(raw), h.home.store.lim.MaxEncodedSize)
	}
	if w.Refresh != nil {
		if strings.TrimSpace(w.Refresh.Instructions) == "" {
			return verr("refresh.instructions", "is required")
		}
		if _, err := RefreshSchedule(w.Refresh.Every, w.ID); err != nil {
			return err
		}
	}
	if _, err := tileFieldsFor(w.Fields, nil, w.Root); err != nil {
		return err
	}
	return nil
}

// PatchHomeData merges data into the fields of home tile id: only the
// named nodes change. Pictures the data names are imported first, outside
// the home lock; the merge itself is done under it on the tile as it is
// then, so a move, resize or retitle made meanwhile is kept.
func (h *Hub) PatchHomeData(ctx context.Context, id string, data map[string]interface{}) (*Result, []Field, error) {
	w, ok := h.HomeWidget(id)
	if !ok {
		return nil, nil, fmt.Errorf("surface: no home tile %q", id)
	}
	draft, err := h.draftData(ctx, w, data, h.store.lim, false)
	if err != nil {
		return nil, nil, err
	}

	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if err := h.loadLocked(); err != nil {
		return nil, nil, err
	}
	cur, ok := h.home.store.widget(homeKey, id)
	if !ok {
		return nil, nil, fmt.Errorf("surface: home tile %q was removed meanwhile", id)
	}
	root, err := graftData(cur, draft, data)
	if err != nil {
		return nil, nil, err
	}
	next := *cur
	next.Root = root
	res, err := h.applyHomeLocked(&Op{Op: OpWidgetPut, Widget: &next}, false)
	if err != nil {
		return nil, nil, err
	}
	return res, cur.Fields, nil
}

// draftData is home tile w's scene with data merged into its fields, checked
// and with its pictures imported. own is resolveTouched's.
func (h *Hub) draftData(ctx context.Context, w *Widget, data map[string]interface{}, lim Limits, own bool) (Node, error) {
	if w.PlacementOnly() || len(w.Fields) == 0 {
		return nil, fmt.Errorf("surface: home tile %q has no fields; patch a node with node_id and node, or give the tile fields with put", w.ID)
	}
	if len(data) == 0 {
		return nil, verr("data", "is required: {\"<field id>\": {<props to change>}}; fields are: %s", fieldIDs(w.Fields))
	}
	draft, err := deepCloneNode(w.Root)
	if err != nil {
		return nil, err
	}
	scenes := map[string]Node{"": draft}
	if err := mergeData(scenes, w.Fields, data, false); err != nil {
		return nil, err
	}
	if err := checkMerged(scenes, data, false, lim); err != nil {
		return nil, err
	}
	if err := h.resolveTouched(ctx, scenes, data, false, own); err != nil {
		return nil, err
	}
	return draft, nil
}

// graftData puts the fields data names from draft into a copy of the tile
// as it is now, so a change made meanwhile elsewhere in it is kept.
func graftData(cur *Widget, draft Node, data map[string]interface{}) (Node, error) {
	root, err := deepCloneNode(cur.Root)
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, f := range cur.Fields {
		known[f.ID] = true
	}
	for key := range data {
		target := findNode(root, key)
		if !known[key] || target == nil {
			return nil, fmt.Errorf("surface: field %q of tile %q changed meanwhile; fields are: %s", key, cur.ID, fieldIDs(cur.Fields))
		}
		merged := findNode(draft, key)
		for k := range target {
			delete(target, k)
		}
		for k, val := range merged {
			target[k] = val
		}
	}
	return root, nil
}

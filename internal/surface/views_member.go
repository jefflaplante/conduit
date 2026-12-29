package surface

import (
	"context"
	"fmt"
	"strings"
	"sync"
)

// Members' saved views: each member has a viewBook of their own, with its
// own storage, so there is no name, listing or limit two people share. What
// a view shows goes through the same paths as the member's other writes:
// their conversation's canvas, ApplyMemberHome's checks for a tile.

type memberViews struct {
	mu        sync.Mutex
	books     map[string]*viewBook
	persister func(pid string) ViewPersister
	notify    func(pid string, list []ViewSummary)
	warn      func(pid string, names []string)
}

// SetMemberViews installs the storage of members' views and who is told
// when a member's list changes or a saved view had to be left out.
func (h *Hub) SetMemberViews(persister func(pid string) ViewPersister, notify func(pid string, list []ViewSummary), warn func(pid string, names []string)) {
	h.members.views.mu.Lock()
	defer h.members.views.mu.Unlock()
	h.members.views.books = nil
	h.members.views.persister, h.members.views.notify, h.members.views.warn = persister, notify, warn
}

// MemberViews is member pid's saved views.
type MemberViews struct {
	*viewBook
	pid string
}

// MemberViews returns member pid's saved views; anyone else has none here.
func (h *Hub) MemberViews(pid string) (MemberViews, error) {
	key, err := memberKey(pid)
	if err != nil {
		return MemberViews{}, err
	}
	m := &h.members.views
	m.mu.Lock()
	defer m.mu.Unlock()
	b := m.books[key]
	if b == nil {
		lim := h.store.lim
		lim.BuiltinOnly = true
		b = &viewBook{hub: h, lim: lim, builtinOnly: true}
		if m.persister != nil {
			b.persister = m.persister(key)
		}
		if notify := m.notify; notify != nil {
			b.notify = func(list []ViewSummary) { notify(key, list) }
		}
		if warn := m.warn; warn != nil {
			b.warnDropped = func(names []string) { warn(key, names) }
		}
		if m.books == nil {
			m.books = map[string]*viewBook{}
		}
		m.books[key] = b
	}
	return MemberViews{viewBook: b, pid: key}, nil
}

// gate is the check of every member write (SetMemberHomeGate).
func (v MemberViews) gate() error {
	v.hub.members.mu.Lock()
	gate := v.hub.members.gate
	v.hub.members.mu.Unlock()
	if gate == nil {
		return nil
	}
	return gate(v.pid)
}

// SaveTileView saves one of the member's own tiles.
func (v MemberViews) SaveTileView(tileID string, in ViewInput) (*View, string, error) {
	if err := v.gate(); err != nil {
		return nil, "", err
	}
	if strings.HasPrefix(tileID, SharedTilePrefix) {
		return nil, "", fmt.Errorf("surface: home tile %q is shared by the owner; only your own tiles can be saved as a view", tileID)
	}
	w, ok := v.hub.MemberHomeWidget(v.pid, tileID)
	return v.saveTile(tileID, w, ok, in)
}

// SavePageView saves the member's own tiles on a page of their home.
func (v MemberViews) SavePageView(pageRef string, in ViewInput) (*View, string, error) {
	if err := v.gate(); err != nil {
		return nil, "", err
	}
	h := v.hub
	h.members.mu.Lock()
	l, err := h.memberLayoutLocked(v.pid)
	h.members.mu.Unlock()
	if err != nil {
		return nil, "", err
	}
	i, err := resolvePage(l.Pages, pageRef)
	if err != nil {
		return nil, "", err
	}
	own := h.members.store.Snapshot(v.pid).Widgets
	return v.savePage(l.Pages[i], memberOwnOnPage(l, own, l.Pages[i].ID), in)
}

// SaveCanvasView saves the canvas of the member's conversation.
func (v MemberViews) SaveCanvasView(sessionKey string, in ViewInput) (*View, string, error) {
	if err := v.gate(); err != nil {
		return nil, "", err
	}
	return v.viewBook.SaveCanvasView(sessionKey, in)
}

// ShowCanvasView shows a canvas view in the member's conversation.
func (v MemberViews) ShowCanvasView(ctx context.Context, sessionKey, name string, data map[string]interface{}) (*Result, *View, error) {
	if err := v.gate(); err != nil {
		return nil, nil, err
	}
	return v.viewBook.ShowCanvasView(ctx, sessionKey, name, data)
}

// ShowTileView puts a tile view on the member's home.
func (v MemberViews) ShowTileView(ctx context.Context, name string, at TileTarget, data map[string]interface{}) (*Result, *View, string, error) {
	return v.showTile(ctx, name, at, data, func(op *Op) (*Result, error) { return v.hub.ApplyMemberHome(v.pid, op) })
}

// ShowPageView puts a page view on the member's home, as Hub.ShowPageView
// does on the owner's: everything is checked first, and only the member's
// own tiles on the page are replaced.
func (v MemberViews) ShowPageView(ctx context.Context, name, pageRef string, data map[string]interface{}) (*Result, Page, *View, error) {
	return v.showPage(ctx, name, pageRef, data, v.putPage)
}

func (v MemberViews) putPage(view *View, pageRef string) (*Result, Page, error) {
	h := v.hub
	h.members.mu.Lock()
	res, page, ops, err := h.putMemberPageLocked(v.pid, view, pageRef)
	deliver, noted := h.members.deliver, h.members.noted
	h.members.mu.Unlock()
	if noted != nil {
		for _, op := range ops {
			noted(v.pid, op)
		}
	}
	if len(ops) > 0 && deliver != nil {
		res.Delivered = deliver(v.pid)
	}
	return res, page, err
}

func (h *Hub) putMemberPageLocked(key string, v *View, pageRef string) (*Result, Page, []*Op, error) {
	if h.members.gate != nil {
		if err := h.members.gate(key); err != nil {
			return nil, Page{}, nil, err
		}
	}
	cur, err := h.memberLayoutLocked(key)
	if err != nil {
		return nil, Page{}, nil, err
	}
	target, create, err := viewPage(cur.Pages, v, pageRef)
	if err != nil {
		return nil, Page{}, nil, err
	}
	next := cur.clone()
	if create {
		next.Main = next.main()
		if next.Pages, target, err = changedPages(cur.Pages, "", v.PageName, 0); err != nil {
			return nil, Page{}, nil, err
		}
	}
	lim := h.members.store.lim
	lim.BuiltinOnly = true
	var puts []*Op
	inView := map[string]bool{}
	refreshing := 0
	for _, w := range h.members.store.Snapshot(key).Widgets {
		if scheduled(w) && !viewHas(v, w.ID) {
			refreshing++
		}
	}
	for _, t := range v.Tiles {
		if strings.HasPrefix(t.ID, SharedTilePrefix) || IsPluginTile(t.ID) {
			return nil, Page{}, nil, fmt.Errorf("surface: tile %s is not one of your own; nothing was changed", t.ID)
		}
		if _, err := Validate(t.Root, lim); err != nil {
			return nil, Page{}, nil, fmt.Errorf("surface: tile %s: %w; nothing was changed", t.ID, err)
		}
		if t.Refresh != nil {
			if err := h.mayRefreshLocked(key, t.ID, t.Refresh, refreshing); err != nil {
				return nil, Page{}, nil, fmt.Errorf("surface: tile %s: %w; nothing was changed", t.ID, err)
			}
			refreshing++
		}
		puts = append(puts, &Op{Op: OpWidgetPut, Widget: &Widget{
			ID: t.ID, Title: t.Title, Slot: HomeScope, Order: t.Order, Span: t.Span, Page: target.ID,
			Refresh: copyRefresh(t.Refresh), Root: t.Root, Fields: fieldsOrEmpty(tileFields(v.Fields, t.ID)),
		}})
		inView[t.ID] = true
		// Shown here on purpose, so an earlier drag does not hold it back.
		delete(next.Places, t.ID)
	}
	own := h.members.store.Snapshot(key).Widgets
	count := len(own)
	for id := range inView {
		if findTile(own, id) == nil {
			count++
		}
	}
	if count > lim.MaxWidgets {
		return nil, Page{}, nil, fmt.Errorf("surface: showing the view needs %d home tiles beside the page's own, limit is %d; remove %d tile(s) first; nothing was changed", count, lim.MaxWidgets, count-lim.MaxWidgets)
	}
	total := &Result{}
	if !sameLayout(cur, next) {
		if w := h.commitLayoutLocked(key, next); w != "" {
			total.Warnings = append(total.Warnings, w)
		}
	}
	var done []*Op
	for i, op := range puts {
		res, err := h.applyMemberLocked(key, op)
		if err != nil {
			return total, target, done, &PartialShowError{Msg: fmt.Sprintf(
				"surface: tile %s could not be put: %v; %d of %d tiles of the view were put and the page's own tiles were kept",
				op.Widget.ID, err, i, len(puts))}
		}
		done = append(done, op)
		total.Rev, total.Nodes = res.Rev, total.Nodes+res.Nodes
		total.Warnings = append(total.Warnings, res.Warnings...)
	}
	if !create {
		for _, w := range memberOwnOnPage(next, own, target.ID) {
			if inView[w.ID] {
				continue
			}
			op := &Op{Op: OpWidgetRemove, WidgetID: w.ID}
			if _, err := h.applyMemberLocked(key, op); err != nil {
				total.Warnings = append(total.Warnings, fmt.Sprintf("tile %s of the page was kept: %v", w.ID, err))
				continue
			}
			done = append(done, op)
		}
	}
	return total, target, done, nil
}

func viewHas(v *View, id string) bool {
	for _, t := range v.Tiles {
		if t.ID == id {
			return true
		}
	}
	return false
}

// PatchMemberData is PatchHomeData for one of member pid's own tiles.
func (h *Hub) PatchMemberData(ctx context.Context, pid, id string, data map[string]interface{}) (*Result, []Field, error) {
	w, ok := h.MemberHomeWidget(pid, id)
	if !ok {
		return nil, nil, fmt.Errorf("surface: no home tile %q", id)
	}
	lim := h.store.lim
	lim.BuiltinOnly = true
	draft, err := h.draftData(ctx, w, data, lim, true)
	if err != nil {
		return nil, nil, err
	}
	cur, ok := h.MemberHomeWidget(pid, id)
	if !ok {
		return nil, nil, fmt.Errorf("surface: home tile %q was removed meanwhile", id)
	}
	root, err := graftData(cur, draft, data)
	if err != nil {
		return nil, nil, err
	}
	res, err := h.ApplyMemberHome(pid, &Op{Op: OpWidgetPut, Widget: &Widget{ID: id, Title: cur.Title, Hidden: cur.Hidden, Root: root}})
	return res, cur.Fields, err
}

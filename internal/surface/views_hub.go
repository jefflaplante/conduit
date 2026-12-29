package surface

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
)

// The hub's saved views: the live list, loading and saving it, telling
// clients when it changes, and canvas views. Tile and page views are in
// views_home.go. Showing a view always goes through the ordinary validated
// paths (Hub.Apply for a canvas, ApplyHome and SetHomePage for the home
// screen), so every limit and check of those paths applies.
//
// Lock order: views.mu is never held while the home lock or the store lock
// is taken; a show reads the view under views.mu, releases it, shows, and
// takes views.mu again to keep the data.

// ViewPersister keeps the saved views. LoadViews returns every saved view;
// SaveView replaces the view with that name; DeleteView forgets one.
type ViewPersister interface {
	LoadViews() ([]*View, error)
	SaveView(v *View) error
	DeleteView(name string) error
}

// ViewsNotifier is told the list of views whenever it changes (a view
// added, forgotten, or its description or kind changed). It is called with
// the views lock held, so it must not call back into the hub's view
// methods.
type ViewsNotifier func(list []ViewSummary)

// viewBook is one person's saved views: the owner's (Hub.views) or a
// member's (views_member.go). Each has its own list, storage and
// listeners, so a name in one book means nothing in another.
type viewBook struct {
	hub *Hub
	lim Limits
	// builtinOnly: a member's scenes hold the built-in node types only.
	builtinOnly bool

	mu        sync.Mutex
	loaded    bool
	persister ViewPersister
	notify    ViewsNotifier
	// warnDropped is told the names of saved views the load left out.
	warnDropped func(names []string)
	views       map[string]*View
	// revs changes for a view whenever it is stored, so a show that read
	// one version does not write its data over a newer one.
	revs    map[string]uint64
	nextRev uint64
}

// SetViewPersister installs the storage behind the owner's saved views.
func (h *Hub) SetViewPersister(p ViewPersister) { h.views.SetViewPersister(p) }

// SetViewsNotifier installs the callback told when the owner's list changes.
func (h *Hub) SetViewsNotifier(fn ViewsNotifier) { h.views.SetViewsNotifier(fn) }

// SetViewLoadWarner is viewBook.SetViewLoadWarner for the owner's views.
func (h *Hub) SetViewLoadWarner(fn func(names []string)) { h.views.SetViewLoadWarner(fn) }

// ViewSummaries lists the owner's views as clients are told about them.
func (h *Hub) ViewSummaries() ([]ViewSummary, error) { return h.views.ViewSummaries() }

// Views returns a copy of every view of the owner's, by name.
func (h *Hub) Views() ([]*View, error) { return h.views.Views() }

// SavedView returns a copy of one of the owner's views.
func (h *Hub) SavedView(name string) (*View, bool) { return h.views.SavedView(name) }

// ForgetView removes one of the owner's saved views.
func (h *Hub) ForgetView(name string) (*View, error) { return h.views.ForgetView(name) }

// SaveCanvasView saves the canvas of sessionKey as one of the owner's views.
func (h *Hub) SaveCanvasView(sessionKey string, in ViewInput) (*View, string, error) {
	return h.views.SaveCanvasView(sessionKey, in)
}

// ShowCanvasView shows one of the owner's canvas views in sessionKey.
func (h *Hub) ShowCanvasView(ctx context.Context, sessionKey, name string, data map[string]interface{}) (*Result, *View, error) {
	return h.views.ShowCanvasView(ctx, sessionKey, name, data)
}

// bumpLocked gives view name a new version and returns it.
func (b *viewBook) bumpLocked(name string) uint64 {
	b.nextRev++
	b.revs[name] = b.nextRev
	return b.nextRev
}

// SetViewPersister installs the storage behind saved views.
func (b *viewBook) SetViewPersister(p ViewPersister) {
	b.mu.Lock()
	b.persister = p
	b.mu.Unlock()
}

// SetViewsNotifier installs the callback told when the list changes.
func (b *viewBook) SetViewsNotifier(fn ViewsNotifier) {
	b.mu.Lock()
	b.notify = fn
	b.mu.Unlock()
}

// SetViewLoadWarner installs fn, told once, when the saved views are
// loaded, the names of the views that were left out because they no
// longer validate (the schema changed, or a field's node is gone).
func (b *viewBook) SetViewLoadWarner(fn func(names []string)) {
	b.mu.Lock()
	b.warnDropped = fn
	b.mu.Unlock()
}

// loadViewsLocked reads the saved views once. A load error is returned and
// retried on the next call. A saved view that no longer validates is
// dropped, reported, and deleted from storage, as a home tile that no
// longer validates is gone after the next home save; otherwise rows that
// are never loaded would sit beside the 64 that are.
func (b *viewBook) loadViewsLocked() error {
	if b.loaded {
		return nil
	}
	views := map[string]*View{}
	b.revs = map[string]uint64{}
	if b.persister != nil {
		saved, err := b.persister.LoadViews()
		if err != nil {
			return fmt.Errorf("surface: could not load the saved views: %w", err)
		}
		var dropped []string
		sort.Slice(saved, func(i, j int) bool { return saved[i] != nil && (saved[j] == nil || saved[i].Name < saved[j].Name) })
		for _, v := range saved {
			if v == nil {
				continue
			}
			if _, dup := views[v.Name]; dup || len(views) >= MaxViews || validateView(v, b.lim) != nil {
				dropped = append(dropped, v.Name)
				continue
			}
			c, err := cloneView(v)
			if err != nil {
				dropped = append(dropped, v.Name)
				continue
			}
			views[c.Name] = c
		}
		var failed []string
		for _, name := range dropped {
			if _, kept := views[name]; kept {
				continue // a duplicate of a view that was kept
			}
			if err := b.persister.DeleteView(name); err != nil {
				failed = append(failed, name+" (not deleted: "+err.Error()+")")
			}
		}
		if len(dropped) > 0 && b.warnDropped != nil {
			b.warnDropped(append(dropped, failed...))
		}
	}
	for name := range views {
		b.bumpLocked(name)
	}
	b.views = views
	b.loaded = true
	return nil
}

// summariesLocked lists the views as clients see them, by name.
func (b *viewBook) summariesLocked() []ViewSummary {
	out := make([]ViewSummary, 0, len(b.views))
	for _, v := range b.views {
		out = append(out, v.Summary())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ViewSummaries lists every view as clients are told about it, by name.
func (b *viewBook) ViewSummaries() ([]ViewSummary, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.loadViewsLocked(); err != nil {
		return []ViewSummary{}, err
	}
	return b.summariesLocked(), nil
}

// Views returns a copy of every view, by name.
func (b *viewBook) Views() ([]*View, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.loadViewsLocked(); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(b.views))
	for name := range b.views {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]*View, 0, len(names))
	for _, name := range names {
		if c, err := cloneView(b.views[name]); err == nil {
			out = append(out, c)
		}
	}
	return out, nil
}

// SavedView returns a copy of one view.
func (b *viewBook) SavedView(name string) (*View, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.loadViewsLocked() != nil {
		return nil, false
	}
	v, ok := b.views[name]
	if !ok {
		return nil, false
	}
	c, err := cloneView(v)
	return c, err == nil
}

// ErrViewNotFound matches (errors.Is) the error of a show whose view does
// not exist or is of another kind, so a client can be told to drop the
// name from its menu while every other failure leaves the menu alone.
var ErrViewNotFound = errors.New("surface: view not found")

// viewNotFoundError keeps the message the agent is shown (it lists the
// views of the wanted kind) and still matches ErrViewNotFound.
type viewNotFoundError struct{ msg string }

func (e viewNotFoundError) Error() string        { return e.msg }
func (e viewNotFoundError) Is(target error) bool { return target == ErrViewNotFound }

// viewForShow returns a copy of view name of kind and its version, or an
// error naming the views of that kind.
func (b *viewBook) viewForShow(name, kind string) (*View, uint64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.loadViewsLocked(); err != nil {
		return nil, 0, err
	}
	v, ok := b.views[name]
	if !ok || v.Kind != kind {
		var names []string
		for n, x := range b.views {
			if x.Kind == kind {
				names = append(names, n)
			}
		}
		sort.Strings(names)
		if ok {
			return nil, 0, viewNotFoundError{fmt.Sprintf("surface: view %q is a %s view, not a %s view", name, v.Kind, kind)}
		}
		return nil, 0, viewNotFoundError{fmt.Sprintf("surface: no %s view %q; %s views: %s", kind, name, kind, listOrNone(names))}
	}
	c, err := cloneView(v)
	return c, b.revs[name], err
}

func listOrNone(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	out := ""
	for i, n := range names {
		if i > 0 {
			out += ", "
		}
		out += n
	}
	return out
}

// storeView validates v and stores it, replacing a view of the same name
// and kind. A view of another kind with that name, or a 65th view, is an
// error. It returns a warning when the view could not be saved.
func (b *viewBook) storeView(v *View) (string, error) {
	if err := validateView(v, b.lim); err != nil {
		return "", err
	}
	c, err := cloneView(v)
	if err != nil {
		return "", err
	}
	c.UpdatedAt = b.hub.store.stamp()
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.loadViewsLocked(); err != nil {
		return "", err
	}
	prev, exists := b.views[c.Name]
	if exists && prev.Kind != c.Kind {
		return "", fmt.Errorf("surface: %q is already a %s view; forget it first or choose another name", c.Name, prev.Kind)
	}
	if !exists && len(b.views) >= MaxViews {
		return "", fmt.Errorf("surface: %d views are saved (the limit); forget one first", MaxViews)
	}
	b.views[c.Name] = c
	b.bumpLocked(c.Name)
	warning := b.persistViewLocked(c)
	if !exists || prev.Description != c.Description {
		b.notifyViewsLocked()
	}
	return warning, nil
}

func (b *viewBook) persistViewLocked(v *View) string {
	if b.persister == nil {
		return ""
	}
	if err := b.persister.SaveView(v); err != nil {
		return "the view is kept but could not be saved, so it will be lost on restart: " + err.Error()
	}
	return ""
}

func (b *viewBook) notifyViewsLocked() {
	if b.notify != nil {
		b.notify(b.summariesLocked())
	}
}

// keepViewData writes the scenes a show produced back into the view, so
// the next show without data starts from them. It writes only when the
// view is still the version rev the show read: a view saved again,
// forgotten or replaced meanwhile is left as it now is. A result that
// would make the view too large is not kept.
func (b *viewBook) keepViewData(name string, rev uint64, update func(v *View)) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.loadViewsLocked() != nil {
		return ""
	}
	v, ok := b.views[name]
	if !ok || b.revs[name] != rev {
		return "the view changed while it was shown, so this data was not kept in it"
	}
	next, err := cloneView(v)
	if err != nil {
		return ""
	}
	update(next)
	if err := validateView(next, b.lim); err != nil {
		return "the data is shown but not kept in the view: " + err.Error()
	}
	next.UpdatedAt = b.hub.store.stamp()
	b.views[name] = next
	b.bumpLocked(name)
	return b.persistViewLocked(next)
}

// ForgetView removes a saved view.
func (b *viewBook) ForgetView(name string) (*View, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.loadViewsLocked(); err != nil {
		return nil, err
	}
	v, ok := b.views[name]
	if !ok {
		names := make([]string, 0, len(b.views))
		for n := range b.views {
			names = append(names, n)
		}
		sort.Strings(names)
		return nil, fmt.Errorf("surface: no view %q; views: %s", name, listOrNone(names))
	}
	if b.persister != nil {
		if err := b.persister.DeleteView(name); err != nil {
			return nil, fmt.Errorf("surface: could not forget view %q: %w", name, err)
		}
	}
	delete(b.views, name)
	delete(b.revs, name)
	b.notifyViewsLocked()
	return v, nil
}

// SaveCanvasView saves the canvas of sessionKey as a canvas view.
func (b *viewBook) SaveCanvasView(sessionKey string, in ViewInput) (*View, string, error) {
	desc, err := checkViewInput(in)
	if err != nil {
		return nil, "", err
	}
	snap := b.hub.store.Snapshot(sessionKey)
	if snap.Canvas == nil || snap.Canvas.Root == nil {
		return nil, "", fmt.Errorf("surface: the canvas of this conversation is empty; draw it with set first, then save it")
	}
	root, err := deepCloneNode(snap.Canvas.Root)
	if err != nil {
		return nil, "", err
	}
	fields, err := resolveFields(in.Fields, map[string]Node{"": root}, []string{""}, false)
	if err != nil {
		return nil, "", err
	}
	v := &View{
		Name: in.Name, Kind: ViewKindCanvas, Description: desc, Fields: fields,
		Canvas: &Canvas{Title: snap.Canvas.Title, Root: root},
	}
	warning, err := b.storeView(v)
	return v, warning, err
}

// prepareScenes merges data into copies of the view's scenes, resolves
// their pictures and validates them. The view itself is not changed.
func (b *viewBook) prepareScenes(ctx context.Context, v *View, data map[string]interface{}) error {
	scenes, order, err := viewScenes(v)
	if err != nil {
		return err
	}
	if err := mergeData(scenes, v.Fields, data, v.Kind == ViewKindPage); err != nil {
		return err
	}
	if err := checkMerged(scenes, data, v.Kind == ViewKindPage, b.lim); err != nil {
		return err
	}
	if err := b.hub.resolveTouched(ctx, scenes, data, v.Kind == ViewKindPage, b.builtinOnly); err != nil {
		return err
	}
	for _, key := range order {
		if _, err := Validate(scenes[key], b.lim); err != nil {
			if key != "" {
				return fmt.Errorf("tile %s: %w", key, err)
			}
			return err
		}
	}
	return nil
}

// ShowCanvasView sets the canvas of sessionKey from view name, with data
// merged into its fields, through the ordinary canvas.set path. With data,
// the merged scene becomes the view's latest data.
func (b *viewBook) ShowCanvasView(ctx context.Context, sessionKey, name string, data map[string]interface{}) (*Result, *View, error) {
	if sessionKey == "" {
		return nil, nil, fmt.Errorf("surface: no session")
	}
	v, rev, err := b.viewForShow(name, ViewKindCanvas)
	if err != nil {
		return nil, nil, err
	}
	if err := b.prepareScenes(ctx, v, data); err != nil {
		return nil, nil, err
	}
	res, err := b.hub.Apply(sessionKey, &Op{Op: OpCanvasSet, BuiltinOnly: b.builtinOnly, Canvas: &Canvas{Title: v.Canvas.Title, Root: v.Canvas.Root}})
	if err != nil {
		return nil, nil, err
	}
	if len(data) > 0 {
		root, err := deepCloneNode(v.Canvas.Root)
		if err != nil {
			return res, v, nil
		}
		if w := b.keepViewData(name, rev, func(saved *View) { saved.Canvas = &Canvas{Title: saved.Canvas.Title, Root: root} }); w != "" {
			res.Warnings = append(res.Warnings, w)
		}
	}
	return res, v, nil
}

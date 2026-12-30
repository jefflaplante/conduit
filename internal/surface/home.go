package surface

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// The home screen is a set of widgets that belongs to the gateway, not to
// a session: it is saved, it survives restarts and session changes, every
// attached owner client shows it, and any turn (a chat, a scheduled job)
// can update it. A session's own widgets keep living in Store.
//
// A home tile may carry a Refresh: the gateway then schedules a recurring
// agent turn that brings the tile up to date. The schedule lives and dies
// with the tile.

// HomeScope is the scope name carried on the wire for home-screen ops.
const HomeScope = "home"

// homeKey is the single key used in the home store.
const homeKey = "home"

// RefreshOff as Refresh.Every turns a tile's refresh off.
const RefreshOff = "off"

// Refresh says how a home tile is kept up to date.
type Refresh struct {
	// Every is an interval (5m, 10m, 15m, 20m, 30m, 1h, 2h, 3h, 4h, 6h, 8h,
	// 12h, 1d) or a five-field cron expression.
	Every string `json:"every"`
	// Instructions tell the refreshing turn what to fetch and show.
	Instructions string `json:"instructions,omitempty"`
}

const maxRefreshInstructions = 1500

// HomePersister saves and loads the home widgets. The gateway provides it.
type HomePersister interface {
	LoadHome() ([]*Widget, error)
	SaveHome(widgets []*Widget) error
}

// HomeDeliverer pushes a home op to every client entitled to the home
// screen, in the form each client takes (home_forms.go), and returns how
// many received it. It is called with the hub's home lock held, so it must
// not call back into the hub's home methods.
type HomeDeliverer func(ch HomeChange) int

// RefreshScheduler creates and removes the recurring job behind a tile's
// Refresh. The gateway provides it on top of its scheduler.
type RefreshScheduler interface {
	SetRefresh(w *Widget, cron string) error
	ClearRefresh(widgetID string) error
}

type homeState struct {
	mu        sync.Mutex // serializes home ops, including save and schedule
	store     *Store
	loaded    bool
	persister HomePersister
	deliver   HomeDeliverer
	refresher RefreshScheduler
	// pages is the page list (home_pages.go); nil until one was saved or
	// made, which means DefaultHomePage alone.
	pages []Page
	// warnDropped is told the ids of saved tiles the load left out.
	warnDropped func(ids []string)
	// onShared is told that a shared tile changed (home_shared.go).
	onShared func()
	// rules are the home rules, in order (home_rules.go).
	rules []HomeRule
}

// SetHomeLoadWarner installs fn, told once, when the saved home screen is
// loaded, the ids of the saved tiles that were left out: a scene that no
// longer validates, or a tile with no scene whose id is not a built-in one.
func (h *Hub) SetHomeLoadWarner(fn func(ids []string)) {
	h.home.mu.Lock()
	h.home.warnDropped = fn
	h.home.mu.Unlock()
}

// SetHomePersister installs the storage behind the home screen.
func (h *Hub) SetHomePersister(p HomePersister) {
	h.home.mu.Lock()
	h.home.persister = p
	h.home.mu.Unlock()
}

// SetHomeDeliverer installs the delivery callback for home ops.
func (h *Hub) SetHomeDeliverer(d HomeDeliverer) {
	h.home.mu.Lock()
	h.home.deliver = d
	h.home.mu.Unlock()
}

// SetRefreshScheduler installs the scheduler behind tile refresh.
func (h *Hub) SetRefreshScheduler(r RefreshScheduler) {
	h.home.mu.Lock()
	h.home.refresher = r
	h.home.mu.Unlock()
}

// loadLocked reads the saved home once. A load error is returned and the
// load is retried on the next call, so a database that is not ready yet
// does not leave the home screen permanently empty.
func (h *Hub) loadLocked() error {
	if h.home.loaded {
		return nil
	}
	if h.home.persister == nil {
		h.home.loaded = true
		return nil
	}
	// Rules first: the pages' layouts and the tiles' sizes depend on them.
	if err := h.loadRulesLocked(); err != nil {
		return err
	}
	var pages []Page
	if pp, ok := h.home.persister.(HomePagesPersister); ok {
		saved, err := pp.LoadHomePages()
		if err != nil {
			return fmt.Errorf("surface: could not load the home pages: %w", err)
		}
		if saved != nil {
			pages = sanitizePages(saved)
		}
	}
	widgets, err := h.home.persister.LoadHome()
	if err != nil {
		return fmt.Errorf("surface: could not load the home screen: %w", err)
	}
	// A tile whose page is not in the list (removed by an older gateway, or
	// the list could not be read) is on the first page.
	known := pages
	if known == nil {
		known = []Page{DefaultHomePage}
	}
	restored := make([]*Widget, 0, len(widgets))
	for _, w := range widgets {
		if w == nil {
			continue
		}
		c := *w
		if c.Page != "" && pageIndex(known, c.Page) < 0 {
			c.Page = ""
		}
		// A field whose node is no longer in the scene is dropped, so a
		// refresh never asks for it.
		c.Fields, _ = tileFieldsFor(nil, &c, c.Root)
		// What clients are sent is worked out from what was saved: the
		// size from the base and the rules, the overridden list from the
		// overrides.
		h.storedLayoutLocked(&c, known)
		restored = append(restored, &c)
	}
	if dropped := h.home.store.restore(homeKey, restored); len(dropped) > 0 && h.home.warnDropped != nil {
		h.home.warnDropped(dropped)
	}
	if pages != nil {
		pages = h.evaluatePagesLocked(pages)
	}
	h.home.pages = pages
	h.home.loaded = true
	return nil
}

// ApplyHome validates, applies, saves and delivers one op on the home
// screen. Only widget ops are meaningful there.
// MaxHomeSpan is the widest a home tile can be, in columns of the client's
// home grid. A client with fewer columns shows the tile at full width.
const MaxHomeSpan = 4

func (h *Hub) ApplyHome(op *Op) (*Result, error) {
	return h.applyHome(op, false)
}

// CheckHomeOp reports why a put or patch on the home screen would not be
// saved, leaving aside whether the chains its list actions name are
// approved: the same checks as ApplyHome, with nothing stored or sent. It
// is asked before the owner is prompted to approve a chain, so that an
// approval is never spent on a tile that is then refused.
func (h *Hub) CheckHomeOp(op *Op) error {
	if op == nil {
		return fmt.Errorf("surface: nil op")
	}
	if op.Op != OpWidgetPut && op.Op != OpWidgetPatch {
		return nil
	}
	check := *op // the check fills in a copy, never the op to apply
	check.CheckOnly = true
	if _, err := h.applyHome(&check, false); err != nil && !errors.Is(err, errCheckOnly) {
		return err
	}
	return nil
}

// DismissHome closes a home tile on the user's behalf, without an agent
// turn. A tile with a refresh schedule is kept, with its schedule, and
// marked Dismissed: clients stop showing it until its content next
// changes. Any other tile is removed. kept reports which happened.
func (h *Hub) DismissHome(id string) (res *Result, kept bool, err error) {
	w, ok := h.HomeWidget(id)
	if !ok {
		return nil, false, fmt.Errorf("surface: no home tile %q", id)
	}
	if w.PlacementOnly() {
		// Closing a built-in tile is each device's own choice; deleting its
		// placement would move it back to page 1 on every device.
		return nil, false, fmt.Errorf("surface: home tile %q is a placement of a built-in tile and is not dismissed", id)
	}
	// A plugin tile is redrawn by the gateway, so it is kept like a
	// scheduled one: removing it would only bring it back at the next draw.
	if (w.Refresh == nil && !IsPluginTile(w.ID)) || w.Hidden {
		res, err = h.ApplyHome(&Op{Op: OpWidgetRemove, WidgetID: id})
		return res, false, err
	}
	closed := *w
	closed.Dismissed = true
	res, err = h.applyHome(&Op{Op: OpWidgetPut, Widget: &closed, Restated: true}, true)
	return res, true, err
}

// SetHomeRefresh gives a tile that has a refresh schedule another one, on
// the user's behalf: every is what a tile's refresh.every takes, RefreshOff
// ends the refreshes and leaves the tile.
func (h *Hub) SetHomeRefresh(id, every string) (*Result, error) {
	w, ok := h.HomeWidget(id)
	if !ok || w.Refresh == nil {
		return nil, fmt.Errorf("surface: no home tile %q with a refresh schedule", id)
	}
	next := *w
	next.Refresh = &Refresh{Every: every, Instructions: w.Refresh.Instructions}
	return h.applyHome(&Op{Op: OpWidgetPut, Widget: &next, Restated: true}, w.Dismissed)
}

// CheckHome ticks or unticks one item of a checklist on a home tile, on
// the user's behalf and without an agent turn. The tile is stored again
// with that one flag changed; its schedule, width and place are kept. It
// reports whether anything changed (false when the item already had that
// state).
func (h *Hub) CheckHome(widgetID, itemID string, done bool) (*Result, bool, error) {
	w, ok := h.HomeWidget(widgetID)
	if !ok {
		return nil, false, fmt.Errorf("surface: no home tile %q", widgetID)
	}
	root, err := deepCloneNode(w.Root)
	if err != nil {
		return nil, false, err
	}
	found, changed := setChecked(root, itemID, done, 0)
	if !found {
		return nil, false, fmt.Errorf("surface: tile %q has no checklist item %q", widgetID, itemID)
	}
	if !changed {
		return &Result{}, false, nil
	}
	next := *w
	next.Root = root
	res, err := h.applyHome(&Op{Op: OpWidgetPut, Widget: &next, Restated: true}, w.Dismissed)
	return res, err == nil, err
}

// deepCloneNode copies a whole tree, so a change to the copy cannot reach
// the stored node.
func deepCloneNode(n Node) (Node, error) {
	raw, err := json.Marshal(n)
	if err != nil {
		return nil, err
	}
	var out Node
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// setChecked finds the first checklist item with itemID under v and sets
// its done flag. It reports whether the item exists and whether the flag
// changed.
func setChecked(v interface{}, itemID string, done bool, depth int) (found, changed bool) {
	if depth > 64 {
		return false, false
	}
	switch t := v.(type) {
	case map[string]interface{}:
		if typ, _ := t["type"].(string); typ == "checklist" {
			items, _ := t["items"].([]interface{})
			for _, entry := range items {
				item, ok := entry.(map[string]interface{})
				if !ok {
					continue
				}
				if id, _ := item["id"].(string); id == itemID {
					was, _ := item["done"].(bool)
					item["done"] = done
					return true, was != done
				}
			}
			return false, false
		}
		for _, child := range t {
			if f, c := setChecked(child, itemID, done, depth+1); f {
				return f, c
			}
		}
	case []interface{}:
		for _, child := range t {
			if f, c := setChecked(child, itemID, done, depth+1); f {
				return f, c
			}
		}
	}
	return false, false
}

// applyHome is ApplyHome; dismissed is the Dismissed flag a put stores
// (true only from DismissHome, so a tool cannot set it and every other
// put clears it).
func (h *Hub) applyHome(op *Op, dismissed bool) (*Result, error) {
	if op == nil {
		return nil, fmt.Errorf("surface: nil op")
	}
	switch op.Op {
	case OpWidgetPut, OpWidgetPatch, OpWidgetRemove, OpWidgetClear:
	default:
		return nil, fmt.Errorf("surface: %q does not apply to the home screen", op.Op)
	}

	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if err := h.loadLocked(); err != nil {
		return nil, err
	}
	return h.applyHomeLocked(op, dismissed)
}

// applyHomeLocked is applyHome with the home lock held and the home
// screen loaded.
func (h *Hub) applyHomeLocked(op *Op, dismissed bool) (*Result, error) {
	// Every write to the home screen passes here: only the gateway's
	// plugin drawer writes a plugin tile (list_plugin.go).
	if err := checkPluginTileOp(op); err != nil {
		return nil, err
	}
	// What the op is about to replace, to see whether a schedule changes.
	before := map[string]*Widget{}
	for _, w := range h.home.store.Snapshot(homeKey).Widgets {
		before[w.ID] = w
	}

	var cron string
	var sizeWarnings []string
	if op.Op == OpWidgetPut && op.Widget != nil {
		w := *op.Widget
		w.Slot = HomeScope
		w.UpdatedAt = ""
		w.Dismissed = dismissed
		w.SharedCopy = false
		prev := before[w.ID]
		// Only ShareHome changes whether a tile is shared: every put,
		// a refresh included, keeps it.
		w.Shared = prev != nil && prev.Shared
		// Where the tile goes and how it is sized: what the put gives,
		// under the rules and the user's own placement (home_rules_eval.go).
		// A put that gives no page, order, span or size keeps the tile's,
		// so a refresh does not undo where the user moved it.
		if w.Span < 0 || w.Span > MaxHomeSpan {
			return nil, verr("widget.span", "is %d: a home tile is 1 to %d columns wide", w.Span, MaxHomeSpan)
		}
		pages := h.pagesLocked()
		wr := tileWrite{from: "put", size: op.Size}
		if op.PluginDraw != "" {
			wr.from = "view"
		}
		if op.Restated {
			// The gateway restating a small change: the tile as stored.
			wr = tileWrite{}
		} else {
			if w.Page != "" {
				// A page reference (id, number or name) becomes the page's id.
				i, err := resolvePage(pages, w.Page)
				if err != nil {
					return nil, err
				}
				page := pages[i].ID
				wr.given.Page = &page
			}
			if w.Order != 0 {
				order := w.Order
				wr.given.Order = &order
			}
			if w.Span != 0 {
				span := w.Span
				wr.given.Span = &span
			}
			if op.PluginDraw != "" {
				// A view's column hint is exactly what it gives on every draw.
				column := CleanWidgetColumn(w.Column)
				wr.given.Column = &column
			}
		}
		// Only the plugin drawer writes a tile's detail; any other put (the
		// user's own change, restated) keeps what the tile has.
		switch {
		case op.PluginDraw != "":
			w.Detail = CleanWidgetDetail(w.Detail)
		case prev != nil:
			w.Detail = prev.Detail
		default:
			w.Detail = ""
		}
		ev := evaluateTile(&w, prev, wr, h.home.rules, pages)
		if ev.ruleMoved {
			orders, _ := h.endSlotsLocked(effectivePage(&w, pages), map[string]bool{w.ID: true}, pages, 1)
			w.Order = orders[0]
		}
		op.Placed = true
		sizeWarnings = ev.warnings
		switch {
		case w.Refresh == nil && prev != nil:
			w.Refresh = prev.Refresh // a plain update keeps the schedule
		case w.Refresh != nil && strings.EqualFold(strings.TrimSpace(w.Refresh.Every), RefreshOff):
			w.Refresh = nil
		}
		if w.Refresh != nil {
			r := *w.Refresh
			r.Every = strings.TrimSpace(r.Every)
			r.Instructions = strings.TrimSpace(r.Instructions)
			if r.Instructions == "" && prev != nil && prev.Refresh != nil {
				r.Instructions = prev.Refresh.Instructions
			}
			if r.Instructions == "" {
				return nil, verr("widget.refresh.instructions", "is required: say what to fetch and how to show it")
			}
			if n := len([]rune(r.Instructions)); n > maxRefreshInstructions {
				return nil, verr("widget.refresh.instructions", "is %d characters, limit is %d", n, maxRefreshInstructions)
			}
			c, err := RefreshSchedule(r.Every, w.ID)
			if err != nil {
				return nil, err
			}
			cron = c
			w.Refresh = &r
		}
		fields, err := tileFieldsFor(w.Fields, prev, w.Root)
		if err != nil {
			return nil, err
		}
		w.Fields = fields
		op.Widget = &w
	}

	stats, err := h.home.store.Apply(homeKey, op)
	if err != nil {
		return nil, err
	}
	if op.Op == OpWidgetPatch {
		// A patch may replace or drop a field's node: keep only the
		// fields still there (storage only; the op itself carries none).
		h.refreshFieldsLocked(op.WidgetID)
	}
	res := &Result{Rev: op.Rev, Warnings: sizeWarnings}
	if stats != nil {
		res.Nodes = stats.Nodes
		res.Actions = stats.Actions
	}

	after := h.home.store.Snapshot(homeKey).Widgets
	if op.Op == OpWidgetPut && op.Widget != nil {
		// Send clients what was stored (with its timestamp), not the input.
		for _, w := range after {
			if w.ID == op.Widget.ID {
				op.Widget = w
			}
		}
	}

	if h.home.persister != nil {
		if err := h.home.persister.SaveHome(after); err != nil {
			res.Warnings = append(res.Warnings, "the change is shown but could not be saved, so it will be lost on restart: "+err.Error())
		}
	}
	res.Warnings = append(res.Warnings, h.syncRefreshLocked(op, before, after, cron)...)

	res.Delivered = h.emitLocked(op, before)
	return res, nil
}

// syncRefreshLocked brings the refresh jobs in line with the tiles after
// an op: a new or changed schedule is (re)created, a tile that lost its
// schedule or was hidden or removed has its job removed. A tile whose
// schedule did not change is left alone, so the refreshing turn's own put
// does not reschedule its job.
func (h *Hub) syncRefreshLocked(op *Op, before map[string]*Widget, after []*Widget, cron string) []string {
	if h.home.refresher == nil {
		for _, w := range after {
			if op.Op == OpWidgetPut && op.Widget != nil && w.ID == op.Widget.ID && w.Refresh != nil {
				return []string{"refresh is set on the tile but the gateway has no scheduler, so it will not run"}
			}
		}
		return nil
	}
	var warnings []string
	now := map[string]*Widget{}
	for _, w := range after {
		now[w.ID] = w
	}
	for id, prev := range before {
		cur, still := now[id]
		if scheduled(prev) && (!still || !scheduled(cur)) {
			if err := h.home.refresher.ClearRefresh(id); err != nil {
				warnings = append(warnings, fmt.Sprintf("could not remove the refresh job for %s: %v", id, err))
			}
		}
	}
	if op.Op == OpWidgetPatch {
		cur, prev := now[op.WidgetID], before[op.WidgetID]
		if scheduled(cur) && scheduled(prev) && !sameFields(prev.Fields, cur.Fields) {
			if c, err := RefreshSchedule(cur.Refresh.Every, cur.ID); err != nil {
				warnings = append(warnings, fmt.Sprintf("the refresh job of %s could not be updated: %v", cur.ID, err))
			} else if err := h.home.refresher.SetRefresh(cur, c); err != nil {
				warnings = append(warnings, fmt.Sprintf("the refresh job of %s could not be updated: %v", cur.ID, err))
			}
		}
	}
	if op.Op == OpWidgetPut && op.Widget != nil {
		cur := now[op.Widget.ID]
		prev := before[op.Widget.ID]
		if scheduled(cur) && (!scheduled(prev) || *prev.Refresh != *cur.Refresh || prev.Title != cur.Title || !sameFields(prev.Fields, cur.Fields)) {
			if err := h.home.refresher.SetRefresh(cur, cron); err != nil {
				warnings = append(warnings, fmt.Sprintf("the tile is saved but its refresh job could not be scheduled: %v", err))
			}
		}
	}
	return warnings
}

func scheduled(w *Widget) bool { return w != nil && w.Refresh != nil && !w.Hidden }

// ReconcileRefresh re-creates the refresh job of every tile that has a
// schedule. The gateway calls it once its scheduler is running, so a job
// lost from the scheduler's own file is restored from the saved tiles.
func (h *Hub) ReconcileRefresh() error {
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if err := h.loadLocked(); err != nil {
		return err
	}
	if h.home.refresher == nil {
		return nil
	}
	var firstErr error
	for _, w := range h.home.store.Snapshot(homeKey).Widgets {
		if !scheduled(w) {
			continue
		}
		cron, err := RefreshSchedule(w.Refresh.Every, w.ID)
		if err == nil {
			err = h.home.refresher.SetRefresh(w, cron)
		}
		if err != nil && firstErr == nil {
			firstErr = fmt.Errorf("tile %s: %w", w.ID, err)
		}
	}
	return firstErr
}

// HomeSnapshot returns the whole home screen as one snapshot op.
func (h *Hub) HomeSnapshot() (*Op, error) {
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if err := h.loadLocked(); err != nil {
		return &Op{Op: OpSnapshot}, err
	}
	return withoutSheets(h.home.store.Snapshot(homeKey)), nil
}

// HomeWidget returns one home tile, if present.
func (h *Hub) HomeWidget(id string) (*Widget, bool) {
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if h.loadLocked() != nil {
		return nil, false
	}
	return h.home.store.widget(homeKey, id)
}

// HomeHasAction reports whether actionID is on the home screen right now.
func (h *Hub) HomeHasAction(actionID string) bool {
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if h.loadLocked() != nil {
		return false
	}
	return h.home.store.HasAction(homeKey, actionID)
}

// refreshFieldsLocked drops the fields of home tile id whose node is no
// longer in its scene. It changes storage only.
func (h *Hub) refreshFieldsLocked(id string) {
	w, ok := h.home.store.widget(homeKey, id)
	if !ok || len(w.Fields) == 0 {
		return
	}
	kept, _ := tileFieldsFor(nil, w, w.Root)
	if sameFields(kept, w.Fields) {
		return
	}
	w.Fields = kept
	_, _ = h.home.store.place(homeKey, w, false)
}

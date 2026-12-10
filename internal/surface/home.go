package surface

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"regexp"
	"strconv"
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
		restored = append(restored, &c)
	}
	h.home.store.restore(homeKey, restored)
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
	if w.Refresh == nil || w.Hidden {
		res, err = h.ApplyHome(&Op{Op: OpWidgetRemove, WidgetID: id})
		return res, false, err
	}
	closed := *w
	closed.Dismissed = true
	res, err = h.applyHome(&Op{Op: OpWidgetPut, Widget: &closed}, true)
	return res, true, err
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
	res, err := h.applyHome(&Op{Op: OpWidgetPut, Widget: &next}, w.Dismissed)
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

	// What the op is about to replace, to see whether a schedule changes.
	before := map[string]*Widget{}
	for _, w := range h.home.store.Snapshot(homeKey).Widgets {
		before[w.ID] = w
	}

	var cron string
	if op.Op == OpWidgetPut && op.Widget != nil {
		w := *op.Widget
		w.Slot = HomeScope
		w.UpdatedAt = ""
		w.Dismissed = dismissed
		prev := before[w.ID]
		if w.Page != "" {
			// A page reference (id, number or name) becomes the page's id.
			pages := h.pagesLocked()
			i, err := resolvePage(pages, w.Page)
			if err != nil {
				return nil, err
			}
			w.Page = pages[i].ID
		} else if prev != nil {
			w.Page = prev.Page // a plain update keeps the page
		}
		if w.Span < 0 || w.Span > MaxHomeSpan {
			return nil, verr("widget.span", "is %d: a home tile is 1 to %d columns wide", w.Span, MaxHomeSpan)
		}
		if w.Span == 0 && prev != nil {
			w.Span = prev.Span // a plain update keeps the width
		}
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
		op.Widget = &w
	}

	stats, err := h.home.store.Apply(homeKey, op)
	if err != nil {
		return nil, err
	}
	res := &Result{Rev: op.Rev}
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
	if op.Op == OpWidgetPut && op.Widget != nil {
		cur := now[op.Widget.ID]
		prev := before[op.Widget.ID]
		if scheduled(cur) && (!scheduled(prev) || *prev.Refresh != *cur.Refresh || prev.Title != cur.Title) {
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
	return h.home.store.Snapshot(homeKey), nil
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

var (
	intervalPattern = regexp.MustCompile(`^([0-9]{1,2})([mhd])$`)
	cronFieldChars  = regexp.MustCompile(`^[0-9*/,\-]+$`)
	everyMinutes    = regexp.MustCompile(`^\*/([0-9]+)$`)
)

// Intervals a refresh may use. Five minutes is the floor: every refresh is
// an agent turn.
var (
	refreshMinutes = []int{5, 10, 15, 20, 30}
	refreshHours   = []int{1, 2, 3, 4, 6, 8, 12}
)

// RefreshSchedule turns a Refresh.Every into a five-field cron expression.
// Interval forms are spread over the hour by a hash of the tile id, so
// tiles on the same interval do not all fire in the same minute.
func RefreshSchedule(every, id string) (string, error) {
	every = strings.ToLower(strings.TrimSpace(every))
	bad := func(msg string) (string, error) {
		return "", verr("widget.refresh.every", "%s (use 5m, 10m, 15m, 20m, 30m, 1h, 2h, 3h, 4h, 6h, 8h, 12h, 1d, a five-field cron expression, or off)", msg)
	}
	if every == "" {
		return bad("is required")
	}
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(id))
	seed := int(hash.Sum32() % 3600)

	if m := intervalPattern.FindStringSubmatch(every); m != nil {
		n, _ := strconv.Atoi(m[1])
		switch m[2] {
		case "m":
			if !containsInt(refreshMinutes, n) {
				return bad("unsupported minute interval")
			}
			var minutes []string
			for at := seed % n; at < 60; at += n {
				minutes = append(minutes, strconv.Itoa(at))
			}
			return strings.Join(minutes, ",") + " * * * *", nil
		case "h":
			if !containsInt(refreshHours, n) {
				return bad("unsupported hour interval")
			}
			if n == 1 {
				return fmt.Sprintf("%d * * * *", seed%60), nil
			}
			return fmt.Sprintf("%d */%d * * *", seed%60, n), nil
		default:
			if n != 1 {
				return bad("only 1d is supported for days")
			}
			return fmt.Sprintf("%d 6 * * *", seed%60), nil
		}
	}

	fields := strings.Fields(every)
	if len(fields) != 5 {
		return bad("is not an interval or a five-field cron expression")
	}
	for _, f := range fields {
		if !cronFieldChars.MatchString(f) {
			return bad("cron fields may use only digits and * / , -")
		}
	}
	minute := fields[0]
	if minute == "*" {
		return bad("runs every minute; the floor is every 5 minutes")
	}
	if m := everyMinutes.FindStringSubmatch(minute); m != nil {
		if n, _ := strconv.Atoi(m[1]); n < 5 {
			return bad("runs more often than every 5 minutes")
		}
	}
	if strings.Count(minute, ",") >= 12 {
		return bad("runs more often than every 5 minutes")
	}
	return strings.Join(fields, " "), nil
}

func containsInt(list []int, n int) bool {
	for _, x := range list {
		if x == n {
			return true
		}
	}
	return false
}

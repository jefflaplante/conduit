package surface

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Op kinds carried on the wire (protocol.SurfaceOp.Op).
const (
	OpCanvasSet    = "canvas.set"
	OpCanvasPatch  = "canvas.patch"
	OpCanvasClear  = "canvas.clear"
	OpWidgetPut    = "widget.put"
	OpWidgetPatch  = "widget.patch"
	OpWidgetRemove = "widget.remove"
	OpWidgetClear  = "widget.clear"
	OpSnapshot     = "snapshot"
)

// Widget slots tell the client where a pinned widget prefers to live.
// "home" puts the widget on the client's home screen as a tile.
var WidgetSlots = []string{"dock", "left", "right", "overlay", "home"}

// Canvas is the large, transient work area.
type Canvas struct {
	Title string `json:"title,omitempty"`
	Root  Node   `json:"root,omitempty"`
}

// Widget is a small, persistent tile pinned to the client's dock.
type Widget struct {
	ID    string `json:"id"`
	Title string `json:"title,omitempty"`
	Slot  string `json:"slot,omitempty"`
	// Order sorts tiles within a slot, lowest first (0 = unset). On the
	// home screen it sorts tiles within their page.
	Order int `json:"order,omitempty"`
	// Page is set only on home tiles: the id of the home page the tile is
	// on, "" for the first page (home_pages.go). Clients that do not know
	// pages are never sent it.
	Page string `json:"page,omitempty"`
	// Hidden asks the client not to show the tile with this id. It is how
	// the agent removes one of the client's built-in home tiles.
	Hidden bool `json:"hidden,omitempty"`
	// Dismissed is set on a home tile the user closed in a client while
	// the tile has a refresh schedule: the tile and its schedule are kept,
	// clients do not show it, and the next change to the tile (its next
	// refresh, or any put or patch) clears the flag and shows it again.
	// A tile without a schedule is removed instead. Set by the gateway
	// only (Hub.DismissHome); a value sent by a tool is ignored there.
	Dismissed bool `json:"dismissed,omitempty"`
	// Span is set only on home tiles: how many columns of the home grid
	// the tile takes (1 to MaxHomeSpan; 0 = the client's default, one).
	Span int `json:"span,omitempty"`
	// Detail is set only on a home tile or sheet the gateway draws from a
	// plugin's view: a short line at the right of the tile's header
	// (rich_nodes.go). A value from anyone else is dropped. Clients that
	// did not declare surface.rich.v1 are never sent it.
	Detail string `json:"detail,omitempty"`
	// Column is set like Detail: the column of a wide page the tile
	// stacks in, 1 to MaxHomeSpan, 0 for none (rich_nodes.go).
	Column int `json:"column,omitempty"`
	// Width, MaxWidth, MaxHeight and Compact are set only on the owner's
	// home tiles: the tile's size limits after rules (tile_size.go).
	// Clients that did not declare surface.layout.v1 are never sent them.
	Width     string `json:"width,omitempty"`
	MaxWidth  int    `json:"max_width,omitempty"`
	MaxHeight int    `json:"max_height,omitempty"`
	Compact   string `json:"compact,omitempty"`
	// Size is the tile's base size: what a put or a plugin's view gave,
	// before rules. Saved, never sent.
	Size *TileSize `json:"-"`
	// Overridden lists the placement properties (page, order, column,
	// span) the user set by hand on an owner's home tile, so a client can
	// offer to reset them (home_rules_eval.go). Worked out from
	// Overrides; only layout clients are sent it.
	Overridden []string `json:"overridden,omitempty"`
	// Overrides are the user's placement choices and the base values they
	// hide. Saved, never sent.
	Overrides *TileOverrides `json:"-"`
	// Refresh is set only on home tiles: how often the gateway re-runs the
	// agent to bring the tile up to date (see home.go).
	Refresh *Refresh `json:"refresh,omitempty"`
	// UpdatedAt is when the widget's content last changed (RFC 3339, UTC).
	// The store stamps it; a value sent by a tool is ignored.
	UpdatedAt string `json:"updated_at,omitempty"`
	Root      Node   `json:"root"`
	// Fields are set only on home tiles: the nodes that carry data, named
	// by a saved view or by a put (views.go). A refresh asks for new
	// values of these only. Never sent to clients, so frames are the same
	// with or without them.
	Fields []Field `json:"-"`
	// Shared is set only on the owner's home tiles: the owner shared the
	// tile with the household members who have a home (home_shared.go).
	// Set by Hub.ShareHome only; a value sent by a tool is ignored, and it
	// is never sent to the owner's clients, so their frames are the same
	// with or without it.
	Shared bool `json:"-"`
	// SharedCopy is set only on the copy of a shared owner tile that a
	// member's client is sent: the tile is the owner's, read-only, and its
	// entity nodes are filtered to the member's grants.
	SharedCopy bool `json:"shared,omitempty"`
}

// Op is one mutation of a session's surface. Rev increases by one per
// applied op so a client can detect a gap and ask for a snapshot.
type Op struct {
	Op       string    `json:"op"`
	Rev      uint64    `json:"rev"`
	Canvas   *Canvas   `json:"canvas,omitempty"`    // canvas.set, snapshot
	Widget   *Widget   `json:"widget,omitempty"`    // widget.put
	Widgets  []*Widget `json:"widgets,omitempty"`   // snapshot
	Pages    []Page    `json:"pages,omitempty"`     // home.pages; home snapshot to paged clients
	WidgetID string    `json:"widget_id,omitempty"` // widget.patch, widget.remove
	NodeID   string    `json:"node_id,omitempty"`   // *.patch
	Node     Node      `json:"node,omitempty"`      // *.patch replacement
	// ItemID and State are the row and its overlay on an item.state op;
	// ItemStates the overlay of every row that has one, on a home snapshot
	// (all tiles) and a home widget.put (that tile), for clients that
	// declared surface.list.v1 (list_items.go). Never stored.
	ItemID     string      `json:"item_id,omitempty"`
	State      *ItemState  `json:"state,omitempty"`
	ItemStates []ItemState `json:"item_states,omitempty"`
	// BuiltinOnly validates the op's scene against the built-in node types
	// only (Limits.BuiltinOnly): a household member's writes. Never sent.
	BuiltinOnly bool `json:"-"`
	// Restated marks a widget.put the gateway made itself to store a small
	// change by the user (a tile closed, moved, a checklist ticked): the
	// rows of its lists are the stored ones, not a new version from the
	// agent, so it says nothing about which rows still exist. Never sent.
	Restated bool `json:"-"`
	// CheckOnly stops the op once everything about it but the chains its
	// list actions name has been validated: nothing is stored
	// (Hub.CheckHomeOp).
	CheckOnly bool `json:"-"`
	// PluginDraw names the plugin whose view the gateway is drawing into
	// one of its tiles (list_plugin.go): only such an op writes a plugin
	// tile, and only its scene may call the plugin's tools. Never sent.
	PluginDraw string `json:"-"`
	// Size is the size a home put gives its tile (tile_size.go); nil
	// keeps the tile's. Never sent.
	Size *SizeInput `json:"-"`
	// Placed marks a home put whose place, detail and column the home hub
	// has worked out (home_rules_eval.go): the store takes them as they
	// are. Never sent.
	Placed bool `json:"-"`
}

type sessionState struct {
	rev      uint64
	canvas   *Canvas
	widgets  map[string]*Widget
	actions  map[string]struct{} // action ids currently on screen
	lastUsed time.Time
	// entities are the entity ids on visible nodes; entityGen changes
	// whenever that set does (entity_node.go).
	entities  map[string]struct{}
	entityGen uint64
	// sources are the entity ids visible nodes reference through
	// `source` (state only, never commands); sparkState those a visible
	// spark is bound to by state (source_binding.go).
	sources    map[string]struct{}
	sparkState map[string]struct{}
	// houses are the houses visible house nodes show (house_node.go).
	houses map[string]struct{}
}

// Store keeps the current surface per session so a client that attaches
// late (or reconnects) can be brought up to date with one snapshot. It is
// the working copy; with a Persister (persist.go) what it holds also
// survives a restart.
type Store struct {
	mu          sync.Mutex
	lim         Limits
	maxSessions int
	sessions    map[string]*sessionState
	now         func() time.Time
	persist     Persister
	entityGen   uint64 // last generation handed out (entity_node.go)
	// tapChain decides whether a tap may run the chain a list action
	// names (list_handlers.go). Nil allows none. Asked when a scene is
	// written, never when one is loaded or restated by the gateway.
	tapChain TapChainGate
	// itemResolver is the agent's side of the row action queue
	// (list_items.go); set on the home store only.
	itemResolver ItemActionResolver
}

// SetTapChains installs the gate for list actions that name a chain.
func (s *Store) SetTapChains(gate TapChainGate) {
	s.mu.Lock()
	s.tapChain = gate
	s.mu.Unlock()
}

func (s *Store) tapChainGate() TapChainGate {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tapChain
}

// errCheckOnly ends a CheckOnly op that would otherwise have been stored.
var errCheckOnly = errors.New("surface: checked only")

// checkWritten is the part of validating a written scene that depends on
// the owner's config.
func (s *Store) checkWritten(op *Op, root Node) error {
	if op.CheckOnly {
		return errCheckOnly
	}
	if op.Restated {
		return nil
	}
	if err := checkListPlugins(root, op.PluginDraw); err != nil {
		return err
	}
	return checkListChains(root, s.tapChain)
}

// NewStore creates a store. maxSessions bounds memory; the least recently
// used session is evicted beyond it (<=0 means 256).
func NewStore(lim Limits, maxSessions int) *Store {
	if maxSessions <= 0 {
		maxSessions = 256
	}
	return &Store{lim: lim, maxSessions: maxSessions, sessions: map[string]*sessionState{}, now: time.Now}
}

func (s *Store) state(sessionKey string) *sessionState {
	st, ok := s.sessions[sessionKey]
	if !ok {
		if len(s.sessions) >= s.maxSessions {
			s.evictOldest()
		}
		st = &sessionState{widgets: map[string]*Widget{}, actions: map[string]struct{}{}}
		s.sessions[sessionKey] = st
		s.loadLocked(sessionKey, st)
	}
	st.lastUsed = s.now()
	return st
}

// stamp is the current time as stored on a widget.
func (s *Store) stamp() string { return s.now().UTC().Format(time.RFC3339) }

// restore loads widgets saved earlier into sessionKey without stamping
// them. Each is validated again (the schema may have changed since it was
// saved); the ids of widgets that no longer validate are returned. Only
// the home screen uses it, so a widget with no scene is kept as a
// placement-only entry (home_pages.go) when its id is a built-in tile's,
// and dropped otherwise.
func (s *Store) restore(sessionKey string, widgets []*Widget) (dropped []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.state(sessionKey)
	for _, w := range widgets {
		if w == nil || !ValidID(w.ID) || len(st.widgets) >= s.lim.MaxWidgets {
			if w != nil {
				dropped = append(dropped, w.ID)
			}
			continue
		}
		if w.PlacementOnly() {
			// Only a client's built-in tile can be drawn without a scene.
			if !IsHomeBuiltIn(w.ID) {
				dropped = append(dropped, w.ID)
				continue
			}
		} else if _, err := Validate(w.Root, s.lim); err != nil {
			dropped = append(dropped, w.ID)
			continue
		}
		copy := *w
		st.widgets[w.ID] = &copy
	}
	if len(st.widgets) > 0 && st.rev == 0 {
		st.rev = 1
	}
	s.reindexActions(st)
	return dropped
}

// widget returns a copy of one widget of a session, if present.
func (s *Store) widget(sessionKey, id string) (*Widget, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.lookupLocked(sessionKey)
	if !ok {
		return nil, false
	}
	w, ok := st.widgets[id]
	if !ok {
		return nil, false
	}
	copy := *w
	return &copy, true
}

func (s *Store) evictOldest() {
	var oldestKey string
	var oldest time.Time
	for k, st := range s.sessions {
		if oldestKey == "" || st.lastUsed.Before(oldest) {
			oldestKey, oldest = k, st.lastUsed
		}
	}
	delete(s.sessions, oldestKey)
}

// Apply validates op against the schema and the session's current state,
// applies it, and stamps op.Rev. The op is not applied on error.
func (s *Store) Apply(sessionKey string, op *Op) (*Stats, error) {
	if sessionKey == "" {
		return nil, fmt.Errorf("surface: no session")
	}
	if op == nil {
		return nil, fmt.Errorf("surface: nil op")
	}
	if raw, err := json.Marshal(op); err != nil {
		return nil, fmt.Errorf("surface: op is not serializable: %w", err)
	} else if len(raw) > s.lim.MaxEncodedSize {
		return nil, fmt.Errorf("surface: op is %d bytes, limit is %d; send less data or split it across widgets", len(raw), s.lim.MaxEncodedSize)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.state(sessionKey)
	stats := &Stats{}
	lim := s.lim
	lim.BuiltinOnly = op.BuiltinOnly

	switch op.Op {
	case OpCanvasSet:
		if op.Canvas == nil || op.Canvas.Root == nil {
			return nil, verr("canvas.root", "is required")
		}
		vs, err := Validate(op.Canvas.Root, lim)
		if err != nil {
			return nil, err
		}
		if err := s.checkWritten(op, op.Canvas.Root); err != nil {
			return nil, err
		}
		stats = vs
		st.canvas = &Canvas{Title: op.Canvas.Title, Root: op.Canvas.Root}

	case OpCanvasPatch:
		if st.canvas == nil || st.canvas.Root == nil {
			return nil, fmt.Errorf("surface: the canvas is empty; use set before patch")
		}
		root, vs, err := s.patched(st.canvas.Root, op.NodeID, op.Node, lim)
		if err != nil {
			return nil, err
		}
		if err := s.checkWritten(op, root); err != nil {
			return nil, err
		}
		stats = vs
		st.canvas.Root = root

	case OpCanvasClear:
		st.canvas = nil

	case OpWidgetPut:
		w := op.Widget
		if w == nil {
			return nil, verr("widget", "is required")
		}
		if !ValidID(w.ID) {
			return nil, verr("widget.id", "must match [A-Za-z0-9][A-Za-z0-9_.-]{0,63}")
		}
		if w.Slot != "" && !contains(WidgetSlots, w.Slot) {
			return nil, verr("widget.slot", "must be one of: %s", strings.Join(WidgetSlots, ", "))
		}
		if w.Order < -1000 || w.Order > 1000 {
			return nil, verr("widget.order", "must be between -1000 and 1000")
		}
		if _, exists := st.widgets[w.ID]; !exists && len(st.widgets) >= s.lim.MaxWidgets {
			return nil, fmt.Errorf("surface: %d widgets are already pinned (limit); remove one first", len(st.widgets))
		}
		vs, err := Validate(w.Root, lim)
		if err != nil {
			return nil, err
		}
		if err := s.checkWritten(op, w.Root); err != nil {
			return nil, err
		}
		stats = vs
		detail, column := "", 0
		if op.Placed {
			// The home hub worked them out (home_rules_eval.go).
			detail, column = w.Detail, w.Column
		} else if op.PluginDraw != "" {
			detail, column = CleanWidgetDetail(w.Detail), CleanWidgetColumn(w.Column)
		} else if prev := st.widgets[w.ID]; prev != nil {
			// Only the plugin drawer writes them; anyone else's put (the
			// user's own change, restated) keeps what the tile has.
			detail, column = prev.Detail, prev.Column
		}
		st.widgets[w.ID] = &Widget{
			Detail: detail, Column: column,
			ID: w.ID, Title: w.Title, Slot: w.Slot, Order: w.Order, Page: w.Page, Hidden: w.Hidden, Span: w.Span,
			Dismissed: w.Dismissed, Shared: w.Shared,
			Width: w.Width, MaxWidth: w.MaxWidth, MaxHeight: w.MaxHeight, Compact: w.Compact, Size: w.Size,
			Overridden: w.Overridden, Overrides: w.Overrides,
			Refresh: w.Refresh, UpdatedAt: s.stamp(), Root: w.Root, Fields: w.Fields,
		}

	case OpWidgetPatch:
		w, ok := st.widgets[op.WidgetID]
		if !ok {
			return nil, fmt.Errorf("surface: no widget %q (pinned: %v)", op.WidgetID, s.widgetIDs(st))
		}
		root, vs, err := s.patched(w.Root, op.NodeID, op.Node, lim)
		if err != nil {
			return nil, err
		}
		if err := s.checkWritten(op, root); err != nil {
			return nil, err
		}
		stats = vs
		w.Root = root
		w.Dismissed = false // new content brings a closed tile back
		w.UpdatedAt = s.stamp()

	case OpWidgetRemove:
		if _, ok := st.widgets[op.WidgetID]; !ok {
			return nil, fmt.Errorf("surface: no widget %q (pinned: %v)", op.WidgetID, s.widgetIDs(st))
		}
		delete(st.widgets, op.WidgetID)

	case OpWidgetClear:
		st.widgets = map[string]*Widget{}

	default:
		return nil, fmt.Errorf("surface: unknown op %q", op.Op)
	}

	st.rev++
	op.Rev = st.rev
	s.reindexActions(st)
	s.saveLocked(sessionKey, st)
	return stats, nil
}

// patched returns a copy of root with the node carrying nodeID replaced by
// replacement, validated as a whole so limits and id uniqueness still hold.
func (s *Store) patched(root Node, nodeID string, replacement Node, lim Limits) (Node, *Stats, error) {
	if !ValidID(nodeID) {
		return nil, nil, verr("node_id", "is required and must be a valid id")
	}
	if replacement == nil {
		return nil, nil, verr("node", "is required")
	}
	if _, has := replacement["id"]; !has {
		// Keep the node addressable for the next patch.
		replacement = cloneNode(replacement)
		replacement["id"] = nodeID
	}
	next, found := replaceNode(root, nodeID, replacement)
	if !found {
		return nil, nil, fmt.Errorf("surface: no node with id %q; ids present: %v", nodeID, collectIDs(root))
	}
	stats, err := Validate(next, lim)
	if err != nil {
		return nil, nil, err
	}
	return next, stats, nil
}

func replaceNode(n Node, id string, replacement Node) (Node, bool) {
	if cur, _ := n["id"].(string); cur == id {
		return replacement, true
	}
	kids, ok := n["children"].([]interface{})
	if !ok {
		return n, false
	}
	for i, k := range kids {
		child, ok := k.(map[string]interface{})
		if !ok {
			continue
		}
		if next, found := replaceNode(child, id, replacement); found {
			out := cloneNode(n)
			newKids := make([]interface{}, len(kids))
			copy(newKids, kids)
			newKids[i] = next
			out["children"] = newKids
			return out, true
		}
	}
	return n, false
}

func cloneNode(n Node) Node {
	out := make(Node, len(n)+1)
	for k, v := range n {
		out[k] = v
	}
	return out
}

func collectIDs(n Node) []string {
	var out []string
	var walk func(Node)
	walk = func(x Node) {
		if id, _ := x["id"].(string); id != "" {
			out = append(out, id)
		}
		kids, _ := x["children"].([]interface{})
		for _, k := range kids {
			if child, ok := k.(map[string]interface{}); ok {
				walk(child)
			}
		}
	}
	walk(n)
	sort.Strings(out)
	return out
}

func collectActions(n Node, into map[string]struct{}) {
	if t, _ := n["type"].(string); t == "action" {
		if id, _ := n["action_id"].(string); id != "" {
			into[id] = struct{}{}
		}
	}
	kids, _ := n["children"].([]interface{})
	for _, k := range kids {
		if child, ok := k.(map[string]interface{}); ok {
			collectActions(child, into)
		}
	}
}

func (s *Store) reindexActions(st *sessionState) {
	st.actions = map[string]struct{}{}
	if st.canvas != nil && st.canvas.Root != nil {
		collectActions(st.canvas.Root, st.actions)
	}
	for _, w := range st.widgets {
		collectActions(w.Root, st.actions)
	}
	s.reindexEntities(st)
}

func (s *Store) widgetIDs(st *sessionState) []string {
	ids := make([]string, 0, len(st.widgets))
	for id := range st.widgets {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Snapshot returns the full current surface as one op (never nil). An
// unknown session yields an empty snapshot at rev 0.
func (s *Store) Snapshot(sessionKey string) *Op {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.lookupLocked(sessionKey)
	if !ok {
		return &Op{Op: OpSnapshot}
	}
	st.lastUsed = s.now()
	return s.snapshotLocked(st)
}

// HasAction reports whether actionID is on the session's surface right now.
// The gateway uses it to drop events for buttons that no longer exist.
func (s *Store) HasAction(sessionKey, actionID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.lookupLocked(sessionKey)
	if !ok {
		return false
	}
	_, ok = st.actions[actionID]
	return ok
}

// Drop forgets a session's surface (session deleted or reset).
func (s *Store) Drop(sessionKey string) {
	s.mu.Lock()
	delete(s.sessions, sessionKey)
	if s.persist != nil {
		_ = s.persist.DeleteSurface(sessionKey)
	}
	s.mu.Unlock()
}

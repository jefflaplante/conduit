package surface

import "sync"

// Deliverer pushes an applied op to every attached client showing
// sessionKey and returns how many received it. The gateway provides it;
// the hub never touches a connection itself.
type Deliverer func(sessionKey string, op *Op) int

// Result is what a tool learns from applying an op.
type Result struct {
	Rev       uint64
	Delivered int // clients that received the op (0 = stored only)
	Nodes     int
	Actions   []string
	// Warnings are problems that did not stop the op (home scope only):
	// the tile changed but could not be saved, or its refresh job failed.
	Warnings []string
	// Unchanged is set by PlaceHome when the tile already was where it was
	// asked to go: nothing was stored or sent.
	Unchanged bool
}

// Hub is the entry point tools use: validate, store, deliver.
type Hub struct {
	store *Store

	mu        sync.RWMutex
	deliver   Deliverer
	templates TemplateLister
	images    ImageImporter // behind image nodes (image.go)

	home homeState // the session-independent home screen (home.go)

	members memberHomes // household members' own home screens (home_members.go)

	views viewBook // the owner's saved views (views_hub.go)

	calls clientCalls // calls to client-declared tools (client_call.go)

	onQueued func(client, tool string) // a call kept for an away client (SetQueuedNotifier)
}

// SetQueuedNotifier installs a callback told each time a call is kept for
// a client that is away (the gateway sends a push notification). Safe for
// concurrent use; the callback must not block.
func (h *Hub) SetQueuedNotifier(f func(client, tool string)) {
	h.mu.Lock()
	h.onQueued = f
	h.mu.Unlock()
}

func (h *Hub) noteQueued(client, tool string) {
	h.mu.RLock()
	f := h.onQueued
	h.mu.RUnlock()
	if f != nil {
		f(client, tool)
	}
}

// NewHub creates a hub over store.
func NewHub(store *Store) *Hub {
	h := &Hub{store: store}
	h.views.hub, h.views.lim = h, store.lim
	h.home.store = NewStore(store.lim, 1)
	h.members.store = NewStore(store.lim, maxMemberHomesCached)
	h.members.plugins = newMemberPluginStore(store.lim)
	return h
}

// SetDeliverer installs the delivery callback. Safe for concurrent use.
func (h *Hub) SetDeliverer(d Deliverer) {
	h.mu.Lock()
	h.deliver = d
	h.mu.Unlock()
}

// Store exposes the underlying store (snapshots, action checks).
func (h *Hub) Store() *Store { return h.store }

// Apply validates and stores op, then delivers it. A session with no
// attached surface client still stores the op, so the client sees it when
// it attaches; Result.Delivered is 0 in that case.
func (h *Hub) Apply(sessionKey string, op *Op) (*Result, error) {
	stats, err := h.store.Apply(sessionKey, op)
	if err != nil {
		return nil, err
	}
	res := &Result{Rev: op.Rev}
	if stats != nil {
		res.Nodes = stats.Nodes
		res.Actions = stats.Actions
	}
	h.mu.RLock()
	d := h.deliver
	h.mu.RUnlock()
	if d != nil {
		res.Delivered = d(sessionKey, op)
	}
	return res, nil
}

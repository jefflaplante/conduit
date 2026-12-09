package entities

import (
	"fmt"
	"sort"
	"sync"
	"time"
)

// DefaultMaxEntities bounds the registry when RegistryOptions leaves it 0.
const DefaultMaxEntities = 5000

// RegistryOptions configures a Registry. Zero values take defaults.
type RegistryOptions struct {
	Policy      *Policy          // nil: DefaultPolicy()
	MaxEntities int              // 0: DefaultMaxEntities
	Now         func() time.Time // nil: time.Now
	// OnSubscriberPanic is called (on the dispatcher goroutine) with the
	// value a subscriber panicked with. The subscriber is skipped for that
	// batch; the others still run. nil: the panic is dropped silently.
	OnSubscriberPanic func(recovered any)
}

// Registry is the thread-safe store of entities, keyed by id. It owns one
// dispatcher goroutine; call Close when done with it.
//
// Sources write through Apply. Several sources may report the same id (for
// example a zigbee2mqtt light and, later, the Home Assistant entity for the
// same bulb once its id is aliased to the zigbee2mqtt one by IEEE address).
// The registry keeps each source's view; the one from the source registered
// with the highest priority (ties: lower source name) is what clients see
// and which source carries commands. When that source drops the entity the
// next one takes over.
//
// Tier and Controllable on the stored view are always computed here from
// the Policy; a source only says whether it has a command path.
type Registry struct {
	disp *dispatcher

	mu      sync.RWMutex
	policy  *Policy
	sources map[string]registered
	recs    map[string]*record
	subs    map[int]func(Change)
	nextSub int
	max     int
	now     func() time.Time
}

type registered struct {
	src      Source
	priority int
}

type record struct {
	views map[string]Entity // by source name, sanitized
	cur   Entity            // what clients see
	src   string            // source of cur
}

// NewRegistry returns an empty registry.
func NewRegistry(opts RegistryOptions) *Registry {
	r := &Registry{
		policy:  opts.Policy,
		sources: map[string]registered{},
		recs:    map[string]*record{},
		subs:    map[int]func(Change){},
		max:     opts.MaxEntities,
		now:     opts.Now,
	}
	if r.policy == nil {
		r.policy = DefaultPolicy()
	}
	if r.max <= 0 {
		r.max = DefaultMaxEntities
	}
	if r.now == nil {
		r.now = time.Now
	}
	r.disp = newDispatcher(2*r.max, r.subscribers, func() []Entity { return r.List(Filter{}) }, opts.OnSubscriberPanic)
	return r
}

// Close stops change delivery. It never waits: it marks the dispatcher
// closed, wakes it and returns, from any goroutine (a subscriber may call
// it). The dispatcher goroutine exits after the delivery in progress, if
// any, returns; changes not yet delivered are dropped and later changes
// are not delivered. Reads and Apply keep working; Subscribe returns a
// no-op. Idempotent. To wait for the goroutine to exit, use
// r.Close(); <-r.Done() — but never from inside a subscriber, which would
// wait for itself.
func (r *Registry) Close() { r.disp.close() }

// Done is closed when the dispatcher goroutine has exited after Close.
func (r *Registry) Done() <-chan struct{} { return r.disp.done }

// Register adds a source. Names must be unique and non-empty.
func (r *Registry) Register(s Source, priority int) error {
	name := s.Name()
	if name == "" {
		return fmt.Errorf("entities: source name is empty")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.sources[name]; dup {
		return fmt.Errorf("entities: source %q already registered", name)
	}
	r.sources[name] = registered{src: s, priority: priority}
	return nil
}

// Apply upserts and removes entities for one source in one step and queues
// the entities whose visible view changed for subscribers (a removed
// entity is reported as its Placeholder). Entities with an invalid id are
// skipped, as are new ids once the registry is full; both are reported in
// the returned error after everything else has been applied.
func (r *Registry) Apply(source string, upsert []Entity, remove []string) error {
	r.mu.Lock()
	if _, ok := r.sources[source]; !ok {
		r.mu.Unlock()
		return fmt.Errorf("entities: source %q is not registered", source)
	}
	now := r.now()
	var changed []Entity
	var badIDs, full int
	for _, raw := range upsert {
		e, ok := sanitize(raw)
		if !ok {
			badIDs++
			continue
		}
		rec := r.recs[e.ID]
		if rec == nil {
			if len(r.recs) >= r.max {
				full++
				continue
			}
			rec = &record{views: map[string]Entity{}}
			r.recs[e.ID] = rec
		}
		rec.views[source] = e
		if c, ok := r.refresh(rec, now); ok {
			changed = append(changed, c)
		}
	}
	for _, id := range remove {
		rec := r.recs[id]
		if rec == nil {
			continue
		}
		if _, ok := rec.views[source]; !ok {
			continue
		}
		delete(rec.views, source)
		if len(rec.views) == 0 {
			delete(r.recs, id)
			changed = append(changed, Placeholder(id))
			continue
		}
		if c, ok := r.refresh(rec, now); ok {
			changed = append(changed, c)
		}
	}
	r.disp.enqueue(changed) // under mu, so queue order is change order
	r.mu.Unlock()

	if badIDs > 0 || full > 0 {
		return fmt.Errorf("entities: source %q: skipped %d entities with invalid ids and %d over the limit of %d", source, badIDs, full, r.max)
	}
	return nil
}

// SetPolicy replaces the policy and queues every entity whose tier or
// controllability changed for subscribers.
func (r *Registry) SetPolicy(p *Policy) {
	if p == nil {
		p = DefaultPolicy()
	}
	r.mu.Lock()
	r.policy = p
	now := r.now()
	var changed []Entity
	for _, rec := range r.recs {
		if c, ok := r.refresh(rec, now); ok {
			changed = append(changed, c)
		}
	}
	r.disp.enqueue(changed)
	r.mu.Unlock()
}

// Policy returns the current policy.
func (r *Registry) Policy() *Policy {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.policy
}

// refresh recomputes rec.cur from its views. It returns a copy of the new
// view and true when it differs from the old one. Caller holds r.mu.
func (r *Registry) refresh(rec *record, now time.Time) (Entity, bool) {
	best, bestPrio := "", 0
	for name := range rec.views {
		prio := r.sources[name].priority
		if best == "" || prio > bestPrio || prio == bestPrio && name < best {
			best, bestPrio = name, prio
		}
	}
	e := rec.views[best].clone()
	settable := e.Controllable
	e.Tier = r.policy.TierOf(e.ID, settable)
	e.Controllable = r.policy.Controllable(e.ID, settable)
	old := rec.cur
	if old.ID != "" && sameView(old, e) {
		rec.src = best
		return Entity{}, false
	}
	e.UpdatedAt = now
	rec.cur, rec.src = e, best
	return e.clone(), true
}

// Subscribe registers fn to receive changes (see Change for deltas and
// resyncs). There is one dispatcher goroutine for all subscribers: it
// calls fn outside every lock, so fn may call any Registry, Commander or
// source method (Close included), but fn must hand off and return quickly,
// because while it runs no other subscriber is delivered to. Changes are
// coalesced while a delivery is pending, so fn sees the latest view of each
// entity and never an older view after a newer one; if changes pile up
// beyond twice MaxEntities, the next delivery is a resync. A panic in fn is
// recovered (see OnSubscriberPanic). The returned cancel is idempotent; a
// change already being delivered when cancel is called may still reach fn
// once. After Close, Subscribe registers nothing and returns a no-op
// cancel.
func (r *Registry) Subscribe(fn func(Change)) (cancel func()) {
	if r.disp.isClosed() {
		return func() {}
	}
	r.mu.Lock()
	id := r.nextSub
	r.nextSub++
	r.subs[id] = fn
	r.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			delete(r.subs, id)
			r.mu.Unlock()
		})
	}
}

func (r *Registry) subscribers() []func(Change) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ids := make([]int, 0, len(r.subs))
	for id := range r.subs {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	out := make([]func(Change), len(ids))
	for i, id := range ids {
		out[i] = r.subs[id]
	}
	return out
}

// Get returns a copy of the entity with this id.
func (r *Registry) Get(id string) (Entity, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	rec := r.recs[id]
	if rec == nil {
		return Entity{}, false
	}
	return rec.cur.clone(), true
}

// commandTarget returns the visible entity and the source that carries its
// commands.
func (r *Registry) commandTarget(id string) (Entity, Source, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	rec := r.recs[id]
	if rec == nil {
		return Entity{}, nil, false
	}
	return rec.cur.clone(), r.sources[rec.src].src, true
}

// Counts returns how many entities the registry holds, how many of them
// are available and how many controllable, under one read lock and
// without copying any entity (for status and health checks).
func (r *Registry) Counts() (total, available, controllable int) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, rec := range r.recs {
		total++
		if rec.cur.Available {
			available++
		}
		if rec.cur.Controllable {
			controllable++
		}
	}
	return total, available, controllable
}

// SourceOf returns the name of the source that carries the entity's
// commands now ("" when the id is unknown).
func (r *Registry) SourceOf(id string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if rec := r.recs[id]; rec != nil {
		return rec.src
	}
	return ""
}

// Filter selects entities for List. Empty fields match everything.
type Filter struct {
	Domain           string
	Area             string
	ControllableOnly bool
}

// List returns copies of the matching entities, sorted by id.
func (r *Registry) List(f Filter) []Entity {
	r.mu.RLock()
	out := make([]Entity, 0, len(r.recs))
	for _, rec := range r.recs {
		e := rec.cur
		if f.Domain != "" && e.Domain != f.Domain || f.Area != "" && e.Area != f.Area ||
			f.ControllableOnly && !e.Controllable {
			continue
		}
		out = append(out, e.clone())
	}
	r.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Snapshot returns one entry per valid id, in the order given: the entity
// when known, else its Placeholder. Invalid and repeated ids are skipped.
func (r *Registry) Snapshot(ids []string) []Entity {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Entity, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if seen[id] || !ValidID(id) {
			continue
		}
		seen[id] = true
		if rec := r.recs[id]; rec != nil {
			out = append(out, rec.cur.clone())
		} else {
			out = append(out, Placeholder(id))
		}
	}
	return out
}

package entities

import (
	"bytes"
	"runtime"
	"sort"
	"strconv"
	"sync"
)

// Change is one delivery to a subscriber.
//
// A delta (Resync false) holds the entities whose visible view changed
// since the last delivery, latest view only, sorted by id. A removed
// entity appears as its Placeholder (state "unknown", unavailable).
//
// A resync (Resync true) holds every entity the registry has, as List
// would return it; anything the subscriber holds that is not in it is
// gone. It is sent instead of a delta when changes piled up faster than a
// subscriber took them (see dispatcher).
type Change struct {
	Resync   bool
	Entities []Entity
}

// dispatcher delivers registry changes to subscribers on its own
// goroutine, outside every lock, so a slow or misbehaving subscriber can
// neither stall a source's message handling nor deadlock by calling back
// into the registry. There is exactly one dispatcher goroutine: while one
// subscriber runs, nobody else is delivered to, so subscribers must hand
// off and return quickly.
//
// Changes are coalesced: while a delivery is pending only the latest view
// of each entity is kept. The pending set is bounded by maxPending; when a
// change would exceed it, the set is dropped and the next delivery is a
// resync instead. A subscriber never sees an older view of an entity after
// a newer one.
type dispatcher struct {
	mu         sync.Mutex
	cond       *sync.Cond
	pending    map[string]Entity
	resync     bool
	maxPending int
	busy       bool
	closed     bool
	done       chan struct{}
	gid        uint64 // the dispatcher goroutine's id, for Close from a subscriber

	subs    func() []func(Change)
	list    func() []Entity
	onPanic func(recovered any)
}

func newDispatcher(maxPending int, subs func() []func(Change), list func() []Entity, onPanic func(any)) *dispatcher {
	d := &dispatcher{
		pending: map[string]Entity{}, maxPending: maxPending, done: make(chan struct{}),
		subs: subs, list: list, onPanic: onPanic,
	}
	d.cond = sync.NewCond(&d.mu)
	started := make(chan struct{})
	go d.run(started)
	<-started
	return d
}

// enqueue records changed views; later views of the same id replace
// earlier ones that have not been delivered yet.
func (d *dispatcher) enqueue(changed []Entity) {
	if len(changed) == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	if !d.resync { // a pending resync already covers every change
		for _, e := range changed {
			d.pending[e.ID] = e
		}
		if len(d.pending) > d.maxPending {
			d.pending = map[string]Entity{}
			d.resync = true
		}
	}
	d.cond.Broadcast()
}

func (d *dispatcher) run(started chan<- struct{}) {
	defer close(d.done)
	d.mu.Lock()
	d.gid = goroutineID()
	d.mu.Unlock()
	close(started)
	for {
		d.mu.Lock()
		for len(d.pending) == 0 && !d.resync && !d.closed {
			d.busy = false
			d.cond.Broadcast() // wake flush
			d.cond.Wait()
		}
		if d.closed {
			d.busy = false
			d.cond.Broadcast()
			d.mu.Unlock()
			return
		}
		var ch Change
		if d.resync {
			ch.Resync = true
		} else {
			ch.Entities = make([]Entity, 0, len(d.pending))
			for _, e := range d.pending {
				ch.Entities = append(ch.Entities, e)
			}
			sort.Slice(ch.Entities, func(i, j int) bool { return ch.Entities[i].ID < ch.Entities[j].ID })
		}
		d.pending, d.resync, d.busy = map[string]Entity{}, false, true
		d.mu.Unlock()

		if ch.Resync {
			// Taken after the flag was cleared: a change made after this
			// List is in pending and is delivered next, so order holds.
			ch.Entities = d.list()
		}
		d.deliver(ch)
	}
}

func (d *dispatcher) deliver(ch Change) {
	subs := d.subs()
	for i, fn := range subs {
		c := ch
		if i < len(subs)-1 { // every subscriber gets its own copies
			c.Entities = make([]Entity, len(ch.Entities))
			for j, e := range ch.Entities {
				c.Entities[j] = e.clone()
			}
		}
		d.call(fn, c)
	}
}

// call runs one subscriber; a panic is recovered and reported, and the
// other subscribers still run.
func (d *dispatcher) call(fn func(Change), c Change) {
	defer func() {
		if r := recover(); r != nil && d.onPanic != nil {
			d.onPanic(r)
		}
	}()
	fn(c)
}

// flush waits until everything enqueued so far has been delivered (or the
// dispatcher is closed).
func (d *dispatcher) flush() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for (len(d.pending) > 0 || d.resync || d.busy) && !d.closed {
		d.cond.Wait()
	}
}

// close stops the goroutine, dropping anything still pending. Called from
// outside it waits for the delivery in progress to return; called from a
// subscriber (on the dispatcher goroutine) it cannot wait for itself, so
// it returns at once and the goroutine exits when that delivery returns.
// Safe to call more than once.
func (d *dispatcher) close() {
	d.mu.Lock()
	d.closed = true
	d.cond.Broadcast()
	self := d.gid == goroutineID()
	d.mu.Unlock()
	if !self {
		<-d.done
	}
}

// goroutineID returns the current goroutine's id from its stack header
// ("goroutine 123 [running]:"). Only used to recognise the dispatcher
// goroutine in close.
func goroutineID() uint64 {
	var buf [64]byte
	b := buf[:runtime.Stack(buf[:], false)]
	b = bytes.TrimPrefix(b, []byte("goroutine "))
	if i := bytes.IndexByte(b, ' '); i > 0 {
		b = b[:i]
	}
	id, _ := strconv.ParseUint(string(b), 10, 64)
	return id
}

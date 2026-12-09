package entities

import (
	"sort"
	"sync"
)

// dispatcher delivers registry changes to subscribers on its own
// goroutine, outside every lock, so a slow or misbehaving subscriber can
// neither stall a source's message handling nor deadlock by calling back
// into the registry.
//
// Changes are coalesced: while a delivery is pending only the latest view
// of each entity is kept, so the queue holds at most one entry per entity.
// A single goroutine delivers, so a subscriber never sees an older view of
// an entity after a newer one.
type dispatcher struct {
	mu      sync.Mutex
	cond    *sync.Cond
	pending map[string]Entity
	busy    bool
	closed  bool
	done    chan struct{}

	subs    func() []func([]Entity)
	onPanic func(recovered any)
}

func newDispatcher(subs func() []func([]Entity), onPanic func(any)) *dispatcher {
	d := &dispatcher{pending: map[string]Entity{}, done: make(chan struct{}), subs: subs, onPanic: onPanic}
	d.cond = sync.NewCond(&d.mu)
	go d.run()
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
	for _, e := range changed {
		d.pending[e.ID] = e
	}
	d.cond.Broadcast()
}

func (d *dispatcher) run() {
	defer close(d.done)
	for {
		d.mu.Lock()
		for len(d.pending) == 0 && !d.closed {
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
		batch := make([]Entity, 0, len(d.pending))
		for _, e := range d.pending {
			batch = append(batch, e)
		}
		d.pending = map[string]Entity{}
		d.busy = true
		d.mu.Unlock()

		sort.Slice(batch, func(i, j int) bool { return batch[i].ID < batch[j].ID })
		d.deliver(batch)
	}
}

func (d *dispatcher) deliver(batch []Entity) {
	subs := d.subs()
	for i, fn := range subs {
		b := batch
		if i < len(subs)-1 { // every subscriber gets its own copies
			b = make([]Entity, len(batch))
			for j, e := range batch {
				b[j] = e.clone()
			}
		}
		d.call(fn, b)
	}
}

// call runs one subscriber; a panic is recovered and reported, and the
// other subscribers still run.
func (d *dispatcher) call(fn func([]Entity), batch []Entity) {
	defer func() {
		if r := recover(); r != nil && d.onPanic != nil {
			d.onPanic(r)
		}
	}()
	fn(batch)
}

// flush waits until everything enqueued so far has been delivered (or the
// dispatcher is closed).
func (d *dispatcher) flush() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for (len(d.pending) > 0 || d.busy) && !d.closed {
		d.cond.Wait()
	}
}

// close stops the goroutine after the delivery in progress, dropping
// anything still pending, and waits for it to exit. Safe to call twice.
func (d *dispatcher) close() {
	d.mu.Lock()
	d.closed = true
	d.cond.Broadcast()
	d.mu.Unlock()
	<-d.done
}

package gateway

import (
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"

	"conduit/internal/entities"
	"conduit/internal/protocol"
)

// Pushing entity state to clients. The registry delivers changes on its
// one dispatcher goroutine; onChange only records them (latest view per
// id, bounded) and returns. One pusher goroutine does everything else on
// a fixed tick, so each client gets at most one entity_state frame per
// tick (four per second):
//
//   - a snapshot when the client asked for one (client_hello,
//     surface_sync), after a resync, when its active session changed, when
//     the set of entities it is shown changed (a scene op on its active
//     session or on the home screen, a tile hidden, dismissed or removed),
//     and after a frame for it was not sent (at most one such catch-up
//     snapshot a second);
//   - otherwise a delta with the changes of the tick that it is shown.
//
// A client whose send buffer is more than half full is skipped for the
// tick (it is owed a snapshot instead), so entity frames never fill the
// buffer that its other frames need: sendToClient closes a connection
// whose buffer is full. Frames are queued without blocking and a slow
// client is never disconnected for entity traffic. A snapshot over
// maxBytes is clipped to its first entities by id. Nothing here holds the
// pusher's lock while calling into the surface store or sending.
//
// A delta computed from changes the registry dispatched just before a
// snapshot may, in a narrow race, briefly show an older state than that
// snapshot; the newer change follows on the next tick.

const (
	// entityPushInterval is the tick: at most one frame per client per
	// tick.
	entityPushInterval = 250 * time.Millisecond
	// maxPendingEntityChanges bounds the changes kept between ticks; past
	// it every client gets a snapshot instead.
	maxPendingEntityChanges = 2 * entities.DefaultMaxEntities
	// staleSnapshotEvery is the least time between two catch-up snapshots
	// for one client.
	staleSnapshotEvery = time.Second
	// maxEntitySnapshotBytes caps one entity_state frame.
	maxEntitySnapshotBytes = 512 << 10
)

type entityPusher struct {
	g        *Gateway
	reg      *entities.Registry
	interval time.Duration
	now      func() time.Time
	maxBytes int

	mu      sync.Mutex
	pending map[string]entities.Entity
	resync  bool
	clients map[string]*entityClient

	stopCh   chan struct{}
	done     chan struct{}
	stopOnce sync.Once
	started  bool
}

// entityClient is the push state of one connection. forced and check are
// guarded by entityPusher.mu; the rest belongs to the pusher goroutine.
type entityClient struct {
	client *Client
	forced bool // send a snapshot on the next tick
	check  bool // recompute the shown set on the next tick

	active    string              // the client's active session when last served
	shown     map[string]struct{} // ids of the last snapshot sent
	owed      bool                // a snapshot was due but the buffer had no room
	recheck   bool                // a check was due but the buffer had no room
	stale     bool                // a delta was not sent: catch-up snapshot due
	lastStale time.Time           // when the last catch-up snapshot went out
	clipped   bool                // the clip warning was logged
}

func newEntityPusher(g *Gateway, reg *entities.Registry) *entityPusher {
	return &entityPusher{
		g: g, reg: reg, interval: entityPushInterval, now: time.Now, maxBytes: maxEntitySnapshotBytes,
		pending: map[string]entities.Entity{}, clients: map[string]*entityClient{},
		stopCh: make(chan struct{}), done: make(chan struct{}),
	}
}

// start runs the tick loop until stop.
func (p *entityPusher) start() {
	p.started = true
	go p.run()
}

func (p *entityPusher) run() {
	defer close(p.done)
	t := time.NewTicker(p.interval)
	defer t.Stop()
	for {
		select {
		case <-p.stopCh:
			return
		case <-t.C:
			p.g.runSafe("entity_push", nil, p.tick)
		}
	}
}

// stop ends the loop and waits for it. Safe to call more than once.
func (p *entityPusher) stop() {
	p.stopOnce.Do(func() { close(p.stopCh) })
	if p.started {
		<-p.done
	}
}

// onChange is the registry subscriber: it records and returns.
func (p *entityPusher) onChange(ch entities.Change) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.clients) == 0 || p.resync {
		return // nobody to tell, or everyone gets a snapshot anyway
	}
	if ch.Resync {
		p.resync, p.pending = true, map[string]entities.Entity{}
		return
	}
	for _, e := range ch.Entities {
		if _, held := p.pending[e.ID]; !held && len(p.pending) >= maxPendingEntityChanges {
			p.resync, p.pending = true, map[string]entities.Entity{}
			return
		}
		p.pending[e.ID] = e
	}
}

// add registers a client and asks for its snapshot.
func (p *entityPusher) add(c *Client) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if ec, ok := p.clients[c.ID]; ok && ec.client == c {
		ec.forced = true
		return
	}
	p.clients[c.ID] = &entityClient{client: c, forced: true}
}

func (p *entityPusher) remove(id string) {
	p.mu.Lock()
	delete(p.clients, id)
	p.mu.Unlock()
}

func (p *entityPusher) force(id string) {
	p.mu.Lock()
	if ec, ok := p.clients[id]; ok {
		ec.forced = true
	}
	p.mu.Unlock()
}

// checkActive marks the clients whose active session is sessionKey.
func (p *entityPusher) checkActive(sessionKey string) {
	if sessionKey == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ec := range p.clients {
		if ec.client.SessionKey() == sessionKey {
			ec.check = true
		}
	}
}

func (p *entityPusher) checkAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ec := range p.clients {
		ec.check = true
	}
}

type entityWork struct {
	ec            *entityClient
	forced, check bool
}

// tick sends each client at most one frame. Called by the loop (and by
// tests directly).
func (p *entityPusher) tick() {
	p.mu.Lock()
	pending, resync := p.pending, p.resync
	p.pending, p.resync = map[string]entities.Entity{}, false
	work := make([]entityWork, 0, len(p.clients))
	for _, ec := range p.clients {
		work = append(work, entityWork{ec: ec, forced: ec.forced || resync, check: ec.check})
		ec.forced, ec.check = false, false
	}
	p.mu.Unlock()

	for _, w := range work {
		p.serve(w, pending)
	}
}

func (p *entityPusher) serve(w entityWork, pending map[string]entities.Entity) {
	ec, c := w.ec, w.ec.client
	if c.Gone() {
		p.remove(c.ID)
		return
	}
	// Moving to another session changes what the client is shown without
	// any scene op; its active session is cheap to read.
	if a := c.SessionKey(); a != ec.active {
		ec.active, w.forced = a, true
	}
	forced := w.forced || ec.owed
	check := w.check || ec.recheck
	now := p.now()
	catchUp := ec.stale && now.Sub(ec.lastStale) >= staleSnapshotEvery

	// Headroom: leave the client's buffer to its other frames.
	if len(c.Send)*2 > cap(c.Send) {
		ec.owed, ec.recheck = forced, check
		if !ec.stale && p.hasShown(ec, pending) {
			ec.stale = true
		}
		return
	}
	ec.owed, ec.recheck = false, false

	if forced || catchUp || check {
		ids := p.g.shownEntities(c)
		set := idSet(ids)
		if forced || catchUp || !sameIDs(set, ec.shown) {
			ok := p.sendSnapshot(ec, p.reg.Snapshot(ids))
			ec.shown = set
			if catchUp || !ok {
				ec.lastStale = now // catch-ups (and retries) at most once a second
			}
			ec.stale = !ok
			return
		}
	}
	if ec.stale {
		return // a catch-up snapshot is due; a delta would not be enough
	}
	var delta []entities.Entity
	for id, e := range pending {
		if _, shown := ec.shown[id]; shown {
			delta = append(delta, e)
		}
	}
	if len(delta) == 0 {
		return
	}
	sort.Slice(delta, func(i, j int) bool { return delta[i].ID < delta[j].ID })
	data, err := p.frame(false, delta)
	if err != nil || len(data) > p.maxBytes || !trySend(c, data) {
		ec.stale = true
	}
}

// hasShown reports whether pending holds a change the client is shown.
func (p *entityPusher) hasShown(ec *entityClient, pending map[string]entities.Entity) bool {
	for id := range pending {
		if _, ok := ec.shown[id]; ok {
			return true
		}
	}
	return false
}

// sendSnapshot queues a snapshot, clipped to the size cap (its first
// entities; the list arrives sorted by id), and reports whether it was
// queued.
func (p *entityPusher) sendSnapshot(ec *entityClient, list []entities.Entity) bool {
	data, err := p.frame(true, list)
	if err == nil && len(data) > p.maxBytes {
		list = p.clip(list)
		if !ec.clipped {
			ec.clipped = true
			p.g.logger.Warn("entity snapshot clipped to the size cap: the client is shown more entities than fit in one frame",
				"component", "home", "client_id", ec.client.ID, "sent", len(list), "cap_bytes", p.maxBytes)
		}
		data, err = p.frame(true, list)
	}
	if err != nil {
		p.g.logger.Error("entity_state not sent", "component", "home", "client_id", ec.client.ID, "error", err)
		return false
	}
	return trySend(ec.client, data)
}

// clip returns the longest prefix of list whose frame fits the cap.
func (p *entityPusher) clip(list []entities.Entity) []entities.Entity {
	budget := p.maxBytes - 256 // the frame's own fields
	n := 0
	for i, e := range list {
		b, err := json.Marshal(e)
		if err != nil {
			break
		}
		budget -= len(b) + 1
		if budget < 0 {
			break
		}
		n = i + 1
	}
	return list[:n]
}

func (p *entityPusher) frame(snapshot bool, list []entities.Entity) ([]byte, error) {
	if list == nil {
		list = []entities.Entity{}
	}
	now := time.Now()
	return json.Marshal(&protocol.EntityState{
		BaseMessage: protocol.BaseMessage{Type: protocol.TypeEntityState, ID: fmt.Sprintf("es_%d", now.UnixNano()), Timestamp: now},
		Snapshot:    snapshot,
		Entities:    list,
	})
}

// trySend queues data without blocking and reports whether it was queued.
func trySend(c *Client, data []byte) bool {
	select {
	case c.Send <- data:
		return true
	default:
		return false
	}
}

func idSet(ids []string) map[string]struct{} {
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set
}

func sameIDs(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for id := range a {
		if _, ok := b[id]; !ok {
			return false
		}
	}
	return true
}

package gateway

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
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
//     surface_sync), after a resync, after a frame for it could not be
//     queued, and when the set of entities it is shown changed (a scene
//     op on a session it has open or on the home screen, a session it
//     opened or switched to, a tile hidden, dismissed or removed);
//   - otherwise a delta with the changes of the tick that it is shown.
//
// Frames are queued without blocking. When a client's send buffer is full
// the frame is not queued and the client gets a full snapshot on a later
// tick instead, so no change is lost for good and a slow client is not
// disconnected for entity traffic. Nothing here holds the pusher's lock
// while calling into the surface store or sending.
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
)

type entityPusher struct {
	g        *Gateway
	reg      *entities.Registry
	interval time.Duration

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

	watchKey string              // the client's open sessions when last checked
	shown    map[string]struct{} // ids of the last snapshot sent
	stale    bool                // a frame could not be queued: snapshot next
}

func newEntityPusher(g *Gateway, reg *entities.Registry) *entityPusher {
	return &entityPusher{
		g: g, reg: reg, interval: entityPushInterval,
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

// checkWatching marks the clients that have sessionKey open.
func (p *entityPusher) checkWatching(sessionKey string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ec := range p.clients {
		if ec.client.Watches(sessionKey) {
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
	// Opening or switching a session changes what the client is shown
	// without any scene op; its list of open sessions is cheap to read.
	if wk := strings.Join(c.WatchedSessions(), "\x00"); wk != ec.watchKey {
		ec.watchKey, w.check = wk, true
	}
	snapshot := w.forced || ec.stale
	if snapshot || w.check {
		ids := p.g.shownEntities(c)
		set := idSet(ids)
		if snapshot || !sameIDs(set, ec.shown) {
			ok := p.send(c, true, p.reg.Snapshot(ids))
			ec.shown, ec.stale = set, !ok
			return
		}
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
	sortEntities(delta)
	if !p.send(c, false, delta) {
		ec.stale = true
	}
}

// send queues one entity_state frame without blocking and reports whether
// it was queued.
func (p *entityPusher) send(c *Client, snapshot bool, list []entities.Entity) bool {
	if list == nil {
		list = []entities.Entity{}
	}
	now := time.Now()
	data, err := json.Marshal(&protocol.EntityState{
		BaseMessage: protocol.BaseMessage{Type: protocol.TypeEntityState, ID: fmt.Sprintf("es_%d", now.UnixNano()), Timestamp: now},
		Snapshot:    snapshot,
		Entities:    list,
	})
	if err != nil {
		p.g.logger.Error("entity_state not sent", "component", "home", "client_id", c.ID, "error", err)
		return false
	}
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

func sortEntities(list []entities.Entity) {
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
}

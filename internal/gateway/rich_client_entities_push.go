package gateway

import (
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"

	"conduit/internal/entities"
	"conduit/internal/monitoring"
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
// client is never disconnected for entity traffic; a client that stays
// over half full gets no state until it drains. No frame exceeds
// maxBytes: a larger snapshot is sent as a snapshot of its first part
// (home tile entities first, then the active session's, each in id order)
// followed by deltas carrying the rest over the next ticks, the rest
// first in each, so no entity is ever dropped and the sequence advances on
// every tick; a new snapshot restarts the sequence. A tick's changes that
// do not fit beside it are carried the same way. Nothing here
// holds the pusher's lock while calling into the surface store or
// sending.
//
// Snapshot entries of entities a visible spark is bound to by state carry
// "history" (rich_client_entities_history.go); deltas never do. History
// counts toward the frame cap: an entry that fits only without it is sent
// without it (the client then starts from the current reading), never
// dropped.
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
	// memberRecheckEvery is how often a member's shown set is recomputed
	// when nothing else asks for it (multi-user phase 4).
	memberRecheckEvery = time.Second
)

type entityPusher struct {
	g        *Gateway
	reg      *entities.Registry
	interval time.Duration
	now      func() time.Time
	maxBytes int

	// hist keeps the readings of entities sparks are bound to; refAt is
	// when the pusher last told it what is referenced (pusher goroutine
	// only).
	hist  *entities.History
	refAt time.Time
	// encodeWarned: an unencodable entity was logged (fit).
	encodeWarned bool

	mu      sync.Mutex
	pending map[string]entities.Entity
	resync  bool
	clients map[string]*entityClient
	// grantView is each entity's tier, area id, device class and
	// security-device mark as last dispatched; a change to any can change
	// what a member is granted (entities.IsSecurity), so it
	// makes every member client recheck on the next tick (memberCheck),
	// not only at its once-a-second recheck.
	grantView   map[string]string
	memberCheck bool
	// indexDirty: the registry changed since the device index was last
	// written (rich_client_entities_index.go); indexAt is when it was.
	indexDirty bool
	indexAt    time.Time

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
	remainder []string            // shown ids of the snapshot not sent yet, in order
	sparks    map[string]struct{} // state-bound spark ids when last checked
	split     bool                // the oversized-snapshot warning was logged
	// A member's connection (phase 4): what it is shown also depends on
	// the members registry (grants, switches) and on the registry's tiers
	// and areas, which change without a scene op. memberGen is the
	// registry generation last served, memberAt when the shown set was
	// last recomputed.
	memberGen uint64
	memberAt  time.Time
	// memberOff: the member's home was found off or the member refused
	// (disabled, removed, expired) at the last recheck.
	memberOff bool
}

func newEntityPusher(g *Gateway, reg *entities.Registry) *entityPusher {
	p := &entityPusher{
		g: g, reg: reg, interval: entityPushInterval, now: time.Now, maxBytes: maxEntitySnapshotBytes,
		pending: map[string]entities.Entity{}, clients: map[string]*entityClient{},
		stopCh: make(chan struct{}), done: make(chan struct{}),
	}
	// The history reads the pusher's clock, so a test that sets p.now
	// drives the grace period too.
	p.hist = entities.NewHistory(entities.HistoryOptions{Now: func() time.Time { return p.now() }})
	return p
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

// onChange is the registry subscriber: it records and returns. The history
// records whether or not a client is connected, so a home tile's trend is
// there when the client comes back.
func (p *entityPusher) onChange(ch entities.Change) {
	p.hist.Record(ch.Entities)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.indexDirty = true
	p.noteGrantViewLocked(ch)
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

// noteGrantViewLocked records the tier and area id of each changed entity
// and asks for a member recheck when one of them moved (a resync counts
// as a move). Callers hold p.mu.
func (p *entityPusher) noteGrantViewLocked(ch entities.Change) {
	if p.grantView == nil {
		p.grantView = map[string]string{}
	}
	if ch.Resync {
		p.memberCheck = true
	}
	for _, e := range ch.Entities {
		v := fmt.Sprintf("%s|%s|%s|%t", e.Tier, e.AreaID, e.DeviceClass, e.OnSecurityDevice)
		old, known := p.grantView[e.ID]
		if known && old != v {
			p.memberCheck = true
		}
		if known || len(p.grantView) < 2*entities.DefaultMaxEntities {
			p.grantView[e.ID] = v
		}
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
	ec := &entityClient{client: c, forced: true}
	if c.TurnPrincipal().IsMember() {
		ec.memberGen = p.g.members.Generation()
	}
	p.clients[c.ID] = ec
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
	defer monitoring.Perf().EntityPushTick.ObserveSince(time.Now())
	p.mu.Lock()
	pending, resync := p.pending, p.resync
	p.pending, p.resync = map[string]entities.Entity{}, false
	memberCheck := p.memberCheck
	p.memberCheck = false
	work := make([]entityWork, 0, len(p.clients))
	for _, ec := range p.clients {
		check := ec.check || memberCheck && ec.client.TurnPrincipal().IsMember()
		work = append(work, entityWork{ec: ec, forced: ec.forced || resync, check: check})
		ec.forced, ec.check = false, false
	}
	p.mu.Unlock()

	p.referenceSparks(work)
	for _, w := range work {
		p.serve(w, pending)
	}
	p.writeIndexIfDue()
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
	now := p.now()
	if c.TurnPrincipal().IsMember() {
		// A grant taken back, the member disabled or expired, or an
		// entity moved out of a granted tier or area must stop the
		// member's state within a tick or a second; a registry change
		// also changes how the owner's shared tiles are filtered, so the
		// member's home screen is sent again.
		if gen := p.g.members.Generation(); gen != ec.memberGen {
			ec.memberGen = gen
			w.check = true
			p.g.sendMemberHome(c)
		} else if now.Sub(ec.memberAt) >= memberRecheckEvery {
			w.check = true
		}
		if w.check {
			ec.memberAt = now
			// Expiry changes nothing on disk: send the emptied home screen
			// as soon as the member is no longer allowed one.
			off := !p.g.memberHomeOn(c.TurnPrincipal())
			if off && !ec.memberOff {
				p.g.sendMemberHome(c)
			}
			ec.memberOff = off
		}
	}
	forced := w.forced || ec.owed
	check := w.check || ec.recheck
	catchUp := ec.stale && now.Sub(ec.lastStale) >= staleSnapshotEvery

	// Headroom: leave the client's buffer to its other frames.
	if len(c.Send)*2 > cap(c.Send) {
		monitoring.Perf().EntityPushSkippedClients.Inc()
		ec.owed, ec.recheck = forced, check
		if !ec.stale && p.hasShown(ec, pending) {
			ec.stale = true
		}
		return
	}
	ec.owed, ec.recheck = false, false

	if forced || catchUp || check {
		shown := p.g.stateEntities(c)
		set := idSet(shown.ordered)
		// A spark newly bound to the state of an entity already shown
		// changes no id but needs a snapshot to bring its history; a
		// spark that goes away needs none.
		gained := gainsAny(shown.sparks, ec.sparks)
		ec.sparks = shown.sparks
		if forced || catchUp || gained || !sameIDs(set, ec.shown) {
			ok := p.sendSnapshot(ec, shown)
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
	// The rest of an oversized snapshot goes first, so it advances on
	// every tick however many changes arrive; then this tick's changes of
	// entities the client already has, in what room is left. Changes that
	// do not fit join the rest and go out on the next ticks (as the
	// entity's state then, which is never older).
	var later map[string]struct{}
	if len(ec.remainder) > 0 {
		later = idSet(ec.remainder)
	}
	var changes []entities.Entity
	for id, e := range pending {
		if _, shown := ec.shown[id]; !shown {
			continue
		}
		if _, notYet := later[id]; !notYet {
			changes = append(changes, e)
		}
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].ID < changes[j].ID })
	var list []entities.Entity
	used := 0
	if len(ec.remainder) > 0 {
		in, rest := p.fit(p.reg.Snapshot(ec.remainder), 0) // the remainder always advances
		list = in
		ec.remainder = entityIDs(rest)
		used, _ = p.size(list)
	}
	in, rest := p.fit(changes, used)
	list = append(list, in...)
	ec.remainder = append(ec.remainder, entityIDs(rest)...)
	if len(list) == 0 {
		return
	}
	data, err := p.frame(false, list)
	if err != nil || len(data) > p.maxBytes || !sendEntityState(c, monitoring.EntityFrameDelta, data) {
		ec.stale = true
	}
}

// entityIDs returns the ids of list, in order.
func entityIDs(list []entities.Entity) []string {
	if len(list) == 0 {
		return nil
	}
	ids := make([]string, len(list))
	for i, e := range list {
		ids[i] = e.ID
	}
	return ids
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

// sendSnapshot queues a snapshot of shown.ordered (in that order), with
// history for shown.sparks, and reports whether it was queued. When it
// would exceed the cap, the frame holds the first entities that fit and
// the rest go out as deltas on the next ticks (ec.remainder).
func (p *entityPusher) sendSnapshot(ec *entityClient, shown stateShown) bool {
	ids := shown.ordered
	list := p.reg.Snapshot(ids)
	for i := range list {
		if _, spark := shown.sparks[list[i].ID]; spark {
			list[i].History = p.hist.Points(list[i].ID)
		}
	}
	in, rest := p.fit(list, 0)
	ec.remainder = entityIDs(rest)
	if len(rest) > 0 && !ec.split {
		ec.split = true
		p.g.logger.Warn("entity snapshot over the frame cap: sending it in parts over the next ticks",
			"component", "home", "client_id", ec.client.ID, "entities", len(list), "first_frame", len(in), "cap_bytes", p.maxBytes)
	}
	data, err := p.frame(true, in)
	if err != nil {
		p.g.logger.Error("entity_state not sent", "component", "home", "client_id", ec.client.ID, "error", err)
		return false
	}
	return sendEntityState(ec.client, monitoring.EntityFrameSnapshot, data)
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

// sendEntityState queues an encoded entity_state frame of the given kind
// (monitoring.EntityFrameSnapshot or EntityFrameDelta) without blocking and
// reports whether it was queued.
func sendEntityState(c *Client, kind int, data []byte) bool {
	if !queueFrame(c, frameEntityState, data) {
		return false
	}
	p := monitoring.Perf()
	p.EntityPushFrames.At(kind).Inc()
	p.EntityPushBytes.At(kind).Add(int64(len(data)))
	return true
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

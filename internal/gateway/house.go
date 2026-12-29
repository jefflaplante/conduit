package gateway

// The house view (`house.v1`, docs/rich-client.md "House view"): the
// owner's house plans (internal/house) with the home devices placed in
// them. A client draws a `house` node from the plan (house_http.go), the
// placements and automations sent here, and the entity states it is pushed
// like any other shown entity (houseShown). Commands are entity_command:
// placing a device grants nothing by itself.
//
// The owner places devices. A member sees a house while the owner shares a
// home tile with it, with only the devices granted to them and without
// automations.

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"conduit/internal/datadir"
	"conduit/internal/entities"
	"conduit/internal/entities/ha"
	"conduit/internal/house"
	"conduit/internal/protocol"
	"conduit/internal/ratelimit"
	"conduit/internal/sandbox"
	"conduit/internal/surface"
)

const (
	// houseWatchEvery is how often a plan imported by the CLI, or a house
	// tile shared or not any more, is looked for.
	houseWatchEvery = 2 * time.Second
	// housePage is the picker's page, and the most one may ask for.
	housePage, housePageMax = 100, 200
	// houseRelationIDs bounds the entity ids in one frame's relations.
	houseRelationIDs = 8000
)

// houseService holds the plans and, in memory, every placement.
type houseService struct {
	files *house.Files
	store *house.Store
	rate  *ratelimit.TokenBuckets

	// write orders changes and the frames that tell them.
	write sync.Mutex

	mu     sync.RWMutex
	placed map[string]map[string]house.Placement
	revs   map[string]int64
	mark   string // what the watcher last saw

	stop context.CancelFunc
	done chan struct{}
}

// initHouse reads the placements and watches the plans. The plans'
// directory is off limits to the agent's file tools.
func (g *Gateway) initHouse(dataDir string) {
	db := g.gatewayDB()
	dd, err := datadir.New(dataDir)
	if db == nil || err != nil {
		return
	}
	h := &houseService{files: house.NewFiles(dd.Root()), store: house.NewStore(db),
		// Drags end in one change each; undo repeats them.
		rate: ratelimit.NewTokenBuckets(30, 5, 1024), done: make(chan struct{})}
	sandbox.DenyTree(h.files.Dir())
	h.placed, h.revs, err = h.store.All(context.Background())
	if err != nil {
		g.logger.Warn("house view disabled: the placements were not read", "error", err)
		return
	}
	g.house = h
	h.mark = g.houseMark()
	if src := g.haSource(); src != nil {
		src.OnRelations(func() { g.sendHouseStates(nil) })
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.stop = cancel
	go func() {
		defer close(h.done)
		tick := time.NewTicker(houseWatchEvery)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				g.runSafe("house watch", nil, g.watchHouses)
			}
		}
	}()
}

func (g *Gateway) stopHouse() {
	if g.house != nil {
		g.house.stop()
		<-g.house.done
	}
}

func (g *Gateway) haSource() *ha.Source {
	if h := g.homeEntities; h != nil && h.ha != nil {
		return h.ha.src
	}
	return nil
}

// houseMark names what decides who is offered the house view and what the
// plans hold.
func (g *Gateway) houseMark() string {
	var b strings.Builder
	ids, _ := g.house.files.IDs()
	for _, id := range ids {
		tag := "bad"
		if p, err := g.house.files.Plan(id); err == nil {
			tag = p.Tag
		}
		b.WriteString(id + "=" + tag + ";")
	}
	if g.surface != nil && g.members.HasHousehold() {
		b.WriteString("shared:" + strings.Join(g.surface.SharedHouses(), ","))
	}
	return b.String()
}

// watchHouses tells every connection when houseMark changed.
func (g *Gateway) watchHouses() {
	mark := g.houseMark()
	h := g.house
	h.mu.Lock()
	same := mark == h.mark
	h.mark = mark
	h.mu.Unlock()
	if same {
		return
	}
	for _, c := range g.allClients() {
		g.resendGatewayInfo(c)
	}
	g.sendHouseStates(nil)
	g.noteEntityHomeChanged()
}

func (g *Gateway) allClients() []*Client {
	if g.ws == nil {
		return nil
	}
	g.ws.ClientMu.RLock()
	defer g.ws.ClientMu.RUnlock()
	out := make([]*Client, 0, len(g.ws.Clients))
	for _, c := range g.ws.Clients {
		out = append(out, c)
	}
	return out
}

// HouseCapable reports whether the client declared house.v1.
func (c *Client) HouseCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.house
}

func (c *Client) setHouseCapable(v bool) {
	c.mu.Lock()
	c.house, c.houses = v, nil
	c.mu.Unlock()
}

func (c *Client) openHouse(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.houses == nil {
		c.houses = map[string]struct{}{}
	}
	if len(c.houses) < house.MaxPlans {
		c.houses[id] = struct{}{}
	}
}

func (c *Client) openHouses() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return sortedKeys(c.houses)
}

// houseAllowed reports whether client may see house id: the owner every
// one, a member one the owner shares on a home tile, while their home is
// on.
func (g *Gateway) houseAllowed(client *Client, id string) bool {
	p := client.TurnPrincipal()
	switch {
	case g.house == nil:
		return false
	case client.Owner && p.IsOwner():
		return true
	}
	return g.memberHomeOn(p) && g.surface != nil && slices.Contains(g.surface.SharedHouses(), id)
}

// houseOffered: gateway_info.supports lists house.v1 for this client: a
// plan is stored that it may see.
func (g *Gateway) houseOffered(client *Client) bool {
	if g.house == nil || g.surface == nil {
		return false
	}
	ids, _ := g.house.files.IDs()
	return slices.ContainsFunc(ids, func(id string) bool { return g.houseAllowed(client, id) })
}

// houseShown returns the entities the client is shown through the house
// nodes of its visible scenes: the devices placed in those houses, and for
// the owner the automations of the house's panel. A member's are not
// filtered by grants here (memberShown does it).
func (g *Gateway) houseShown(client *Client) []string {
	h := g.house
	if h == nil || g.surface == nil || !client.HouseCapable() {
		return nil
	}
	houses := map[string]struct{}{}
	owner := client.Owner && client.TurnPrincipal().IsOwner()
	if !owner {
		if client.MemberHomeCapable() {
			for _, id := range g.surface.SharedHouses() {
				houses[id] = struct{}{}
			}
		}
	} else {
		if client.HomeCapable() {
			for _, id := range g.surface.HomeShownHouses() {
				houses[id] = struct{}{}
			}
		}
		if key := client.SessionKey(); key != "" {
			for _, id := range g.surface.Store().ShownHouses(key) {
				houses[id] = struct{}{}
			}
		}
	}
	if len(houses) == 0 {
		return nil
	}
	ids := map[string]struct{}{}
	h.mu.RLock()
	for id := range houses {
		for entity := range h.placed[id] {
			if _, is := house.CameraOf(entity); !is {
				ids[entity] = struct{}{}
			}
		}
	}
	h.mu.RUnlock()
	if src := g.haSource(); owner && src != nil {
		for _, id := range src.Automations() {
			ids[id] = struct{}{}
		}
	}
	return sortedKeys(ids)
}

// houseState is house id as the client may see it.
func (g *Gateway) houseState(client *Client, id string) *protocol.HouseState {
	h := g.house
	owner := client.Owner && client.TurnPrincipal().IsOwner()
	st := &protocol.HouseState{BaseMessage: pushFrameBase(protocol.TypeHouseState), House: id,
		Editable: owner, Shows: true, Outside: true, Placements: []house.Placement{}, Automations: []ha.Relation{}}
	if p, err := h.files.Plan(id); err == nil {
		st.Plan = p.Tag
	}
	var allowed func(string) bool
	if !owner {
		allowed = g.memberEntityAllowed(client.TurnPrincipal())
	}
	cameras := g.houseCamerasShown(client)
	st.DoorCameras = cameras
	h.mu.RLock()
	st.Rev = h.revs[id]
	for entity, at := range h.placed[id] {
		if _, is := house.CameraOf(entity); is {
			if cameras {
				st.Placements = append(st.Placements, at)
			}
		} else if owner || (allowed != nil && allowed(entity)) {
			if !cameras {
				at.Camera = ""
			}
			st.Placements = append(st.Placements, at)
		}
	}
	h.mu.RUnlock()
	sort.Slice(st.Placements, func(i, j int) bool { return st.Placements[i].Entity < st.Placements[j].Entity })
	if src := g.haSource(); owner && src != nil {
		left := houseRelationIDs
		for _, r := range src.Relations() {
			if left -= len(r.Triggers) + len(r.Targets); left < 0 {
				r.Triggers, r.Targets = []string{}, []string{}
			}
			st.Relations = st.Relations || len(r.Triggers)+len(r.Targets) > 0
			st.Automations = append(st.Automations, r)
		}
	}
	return st
}

// sendHouseStates sends the houses each connection has open again; only,
// when set, picks the connections.
func (g *Gateway) sendHouseStates(only func(*Client) bool) {
	h := g.house
	if h == nil {
		return
	}
	h.write.Lock()
	defer h.write.Unlock()
	g.sendHouseStatesLocked(only)
}

func (g *Gateway) sendHouseStatesLocked(only func(*Client) bool) {
	for _, c := range g.allClients() {
		if only != nil && !only(c) {
			continue
		}
		for _, id := range c.openHouses() {
			if g.houseAllowed(c, id) {
				g.sendToClient(c, g.houseState(c, id))
			}
		}
	}
}

func (g *Gateway) houseResult(client *Client, requestID, code, message string) {
	g.sendToClient(client, &protocol.HouseResult{BaseMessage: pushFrameBase(protocol.TypeHouseResult), RequestID: requestID,
		OK: code == "", Code: code, Message: message})
}

// houseGate answers a frame that may not be served. edit: it changes
// something, or lists devices to place.
func (g *Gateway) houseGate(client *Client, requestID string, id *string, edit bool) bool {
	if *id == "" {
		*id = surface.DefaultHouse
	}
	switch {
	case !client.HouseCapable():
		return false // it never said house.v1: it would not know the answer
	case g.house == nil:
		g.houseResult(client, requestID, "unavailable", "the house view is not available on this gateway")
	case !g.house.rate.Allow(client.ID):
		g.houseResult(client, requestID, "rate_limited", "too many changes; try again in a moment")
	case !house.ValidID(*id):
		g.houseResult(client, requestID, "invalid_request", "house is not a valid id")
	case !g.houseAllowed(client, *id) || (edit && !client.TurnPrincipal().IsOwner()):
		g.houseResult(client, requestID, "not_allowed", "this house is not available on this connection")
	default:
		return true
	}
	return false
}

func (g *Gateway) handleHouseGet(client *Client, msg *protocol.HouseGet) {
	if !g.houseGate(client, msg.RequestID, &msg.House, false) {
		return
	}
	g.house.write.Lock()
	defer g.house.write.Unlock()
	client.openHouse(msg.House)
	st := g.houseState(client, msg.House)
	st.RequestID = msg.RequestID
	g.sendToClient(client, st)
}

// errUnknownEntity: only a device the gateway knows can be placed.
var errUnknownEntity = errors.New("the gateway does not know this device, or it is not one that has a place")

// placeable: a scene, script or automation is nowhere in the house. For
// cameras see placeableCamera.
func (g *Gateway) placeable(id string) (entities.Entity, bool) {
	h := g.homeEntities
	if h == nil || !entities.ValidID(id) || entities.Opaque(entities.DomainOf(id)) {
		return entities.Entity{}, false
	}
	return h.reg.Get(id)
}

func houseCode(err error) string {
	switch {
	case errors.Is(err, house.ErrNoPlan):
		return "no_plan"
	case errors.Is(err, house.ErrPlacement):
		return "invalid_request"
	case errors.Is(err, house.ErrFull):
		return "full"
	case errors.Is(err, house.ErrNotPlaced):
		return "not_placed"
	case errors.Is(err, errUnknownEntity):
		return "unknown_entity"
	}
	return "unavailable"
}

// placeInHouse stores a placement and tells every connection but from.
func (g *Gateway) placeInHouse(ctx context.Context, from *Client, id string, at house.Placement) (house.Placement, int64, error) {
	h := g.house
	plan, err := h.files.Plan(id)
	if err != nil {
		return at, 0, err
	}
	if cam, is := house.CameraOf(at.Entity); is {
		if !g.placeableCamera(ctx, from, id, cam) {
			return at, 0, errUnknownEntity
		}
		at.Shows, at.Camera = "", ""
	} else if _, ok := g.placeable(at.Entity); !ok {
		return at, 0, errUnknownEntity
	}
	if at, err = plan.Check(at); err != nil {
		return at, 0, err
	}
	if cam, is := house.CameraOf(at.Camera); is && !g.choosableCamera(ctx, from, id, at.Entity, cam) {
		return at, 0, errUnknownEntity
	}
	if from != nil && !g.houseCamerasShown(from) {
		at.Camera = "" // it is not told of a choice, so it makes none
	}
	h.write.Lock()
	defer h.write.Unlock()
	h.mu.RLock()
	was, placed := h.placed[id][at.Entity]
	h.mu.RUnlock()
	if at.Shows == "" {
		// Moved by an app or the agent that does not say: as it was.
		at.Shows = was.Shows
	}
	switch at.Camera {
	case "":
		at.Camera = was.Camera
	case house.CameraAuto:
		at.Camera = ""
	}
	if placed {
		at = plan.Kept(at, &was)
	} else {
		at = plan.Kept(at, nil)
	}
	rev, err := h.store.Put(ctx, id, at)
	if err != nil {
		return at, 0, err
	}
	h.mu.Lock()
	if h.placed[id] == nil {
		h.placed[id] = map[string]house.Placement{}
	}
	h.placed[id][at.Entity], h.revs[id] = at, rev
	h.mu.Unlock()
	g.houseChangedLocked(from, &protocol.HouseChanged{BaseMessage: pushFrameBase(protocol.TypeHouseChanged), House: id, Rev: rev, Placed: &at})
	return at, rev, nil
}

func (g *Gateway) unplaceInHouse(ctx context.Context, from *Client, id, entity string) (int64, error) {
	h := g.house
	h.write.Lock()
	defer h.write.Unlock()
	rev, err := h.store.Delete(ctx, id, entity)
	if err != nil {
		return 0, err
	}
	h.mu.Lock()
	delete(h.placed[id], entity)
	h.revs[id] = rev
	h.mu.Unlock()
	g.houseChangedLocked(from, &protocol.HouseChanged{BaseMessage: pushFrameBase(protocol.TypeHouseChanged), House: id, Rev: rev, Removed: entity})
	return rev, nil
}

// houseChangedLocked tells the owner's other connections of a change, and
// members (who see only what they are granted) the whole house again.
func (g *Gateway) houseChangedLocked(from *Client, msg *protocol.HouseChanged) {
	for _, c := range g.allClients() {
		if c != from && c.TurnPrincipal().IsOwner() && slices.Contains(c.openHouses(), msg.House) && g.houseAllowed(c, msg.House) {
			g.sendToClient(c, g.houseChangeFor(c, msg))
		}
	}
	g.sendHouseStatesLocked(func(c *Client) bool { return c.TurnPrincipal().IsMember() })
	// What is placed is shown: its state follows on the next tick.
	g.noteEntityHomeChanged()
}

func (g *Gateway) handleHousePlace(ctx context.Context, client *Client, msg *protocol.HousePlace) {
	if !g.houseGate(client, msg.RequestID, &msg.House, true) {
		return
	}
	at, rev, err := g.placeInHouse(ctx, client, msg.House, msg.Placement)
	if !g.houseCamerasShown(client) {
		at.Camera = ""
	}
	g.answerHouse(client, msg.RequestID, msg.House, rev, &at, err)
}

func (g *Gateway) handleHouseUnplace(ctx context.Context, client *Client, msg *protocol.HouseUnplace) {
	if !g.houseGate(client, msg.RequestID, &msg.House, true) {
		return
	}
	rev, err := g.unplaceInHouse(ctx, client, msg.House, msg.Entity)
	g.answerHouse(client, msg.RequestID, msg.House, rev, nil, err)
}

func (g *Gateway) answerHouse(client *Client, requestID, id string, rev int64, at *house.Placement, err error) {
	if err != nil {
		code, text := houseCode(err), err.Error()
		if code == "unavailable" {
			g.logger.Warn("house: a change was not stored", "error", err)
			text = "the change could not be stored"
		}
		g.houseResult(client, requestID, code, text)
		return
	}
	g.sendToClient(client, &protocol.HouseResult{BaseMessage: pushFrameBase(protocol.TypeHouseResult), RequestID: requestID,
		OK: true, House: id, Rev: rev, Placed: at})
}

func (g *Gateway) handleHouseEntities(client *Client, msg *protocol.HouseEntities) {
	if !g.houseGate(client, msg.RequestID, &msg.House, true) {
		return
	}
	limit := msg.Limit
	if limit <= 0 {
		limit = housePage
	}
	limit = min(limit, housePageMax)
	out := &protocol.HouseEntitiesList{BaseMessage: pushFrameBase(protocol.TypeHouseEntitiesList), RequestID: msg.RequestID,
		House: msg.House, Entities: []protocol.HouseEntity{}}
	placed := map[string]struct{}{}
	g.house.mu.RLock()
	for id := range g.house.placed[msg.House] {
		placed[id] = struct{}{}
	}
	g.house.mu.RUnlock()
	query := strings.ToLower(strings.TrimSpace(msg.Query))
	all := g.houseCameraEntities(context.Background(), client)
	for _, e := range g.HomeList(entities.Filter{}) {
		if e.PartOf != "" {
			if _, whole := g.homeEntities.reg.Get(e.PartOf); whole {
				continue // a door's sensor: the door shows it
			}
		}
		if !entities.Opaque(e.Domain) {
			all = append(all, protocol.HouseEntity{ID: e.ID, Name: e.Name, Domain: e.Domain, Area: e.Area, Controllable: e.Controllable})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })
	for _, e := range all {
		if _, is := placed[e.ID]; is || e.ID <= msg.After {
			continue
		}
		if query != "" && !strings.Contains(strings.ToLower(e.Name+"\n"+e.ID+"\n"+e.Area), query) {
			continue
		}
		if len(out.Entities) == limit {
			out.More = true
			break
		}
		out.Entities = append(out.Entities, e)
	}
	g.sendToClient(client, out)
}

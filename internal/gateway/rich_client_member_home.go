package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"conduit/internal/entities"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// Members' home screens (multi-user design 7, phase 4; docs/rich-client.md
// "Member home screen"). A member whose registry entry turns home on
// (members.Limits.Home) and whose client declares surface.home.v1 gets a
// home screen of their own: their tiles (written by their Widget tool
// with slot "home") plus the owner's shared tiles, read-only, with every
// device filtered to the member's grants, on pages of the member's own
// (member_pages.go). The owner's home screen, pages, saved views and tile
// refresh jobs are never sent to, listed for or changed by a member: they stay on the owner's paths, which check
// Client.HomeCapable (owner connections only).
//
// A member home is always sent whole, as a home-scope snapshot with a
// gateway-wide increasing rev: it is small, and it mixes the member's
// tiles with views of the owner's, which change independently.

// memberHomeSender serializes member home sends: each snapshot is computed
// and queued under mu, so a client never receives an older home after a
// newer one.
type memberHomeSender struct {
	mu sync.Mutex
	// revs is each member's home rev, so a member's client never sees a
	// gap caused by another member's sends. Guarded by mu.
	revs map[string]uint64
	// pending coalesces the sends a burst of shared-tile changes asks for.
	pending atomic.Bool
	// areaSeen caches noteAreaGrant's "already recorded" answers.
	areaSeen sync.Map
}

// nextRev returns member pid's next home rev. Callers hold mu.
func (s *memberHomeSender) nextRev(pid string) uint64 {
	if s.revs == nil {
		s.revs = map[string]uint64{}
	}
	s.revs[pid]++
	return s.revs[pid]
}

// MemberHomeCapable reports whether the client is a member's surface
// client that declared surface.home.v1 while the member's home was on.
func (c *Client) MemberHomeCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.memberHome
}

func (c *Client) setMemberHomeCapable(v bool) {
	c.mu.Lock()
	c.memberHome = v
	c.mu.Unlock()
}

// initMemberHome gives the hub the members' home storage and delivery.
func (g *Gateway) initMemberHome(hub *surface.Hub) {
	hub.SetMemberHomePersister(memberHomeStore{db: func() *sql.DB {
		if g.sessions == nil {
			return nil
		}
		return g.sessions.DB()
	}})
	hub.SetMemberHomeDeliverer(g.deliverMemberHome)
	g.initMemberPages(hub)
	// The row action queue follows the member's own tiles, like the owner's.
	hub.SetMemberHomeOpNotifier(g.noteTileOpForItems)
	// Every write to a member's home checks the registry first (the
	// member may act, home on), whoever asks: the Widget tool or a frame.
	hub.SetMemberHomeGate(g.memberHomeGate)
	hub.SetMemberHomeExtras(g.memberHomeExtras, g.memberRefreshCheck)
	hub.SetSharedNotifier(g.noteSharedHomeChanged)
	hub.SetOwnerHouseholdTiles(g.ownerHouseholdTiles())
}

// errMemberHomeOff refuses a write to a member home the member may not
// have now; the same words as a member without a home.
var errMemberHomeOff = errors.New("the home screen can only be changed from the owner's own conversation or a scheduled job")

// memberHomeGate is the hub's check before every write to member pid's
// home: the member may act now (not disabled, removed or expired) and has
// home on.
func (g *Gateway) memberHomeGate(pid string) error {
	p, err := principal.Member(pid)
	if err != nil || !g.memberHomeOn(p) {
		return errMemberHomeOff
	}
	return nil
}

// memberHomeMember returns member p's entry when p may act now and has
// home on.
func (g *Gateway) memberHomeMember(p principal.Principal) (members.Member, bool) {
	if !p.IsMember() {
		return members.Member{}, false
	}
	m, err := g.memberFor(p)
	if err != nil || !m.HomeOn() {
		return members.Member{}, false
	}
	return m, true
}

// memberHomeOn reports whether member p may use a home screen now.
func (g *Gateway) memberHomeOn(p principal.Principal) bool {
	_, ok := g.memberHomeMember(p)
	return ok
}

// memberEntitiesOn reports whether member p is shown home devices at all:
// home devices are running, the member may act, has home on and has at
// least one grant. A member with no grants gets no device effect.
func (g *Gateway) memberEntitiesOn(p principal.Principal) bool {
	if g.homeEntities == nil {
		return false
	}
	m, ok := g.memberHomeMember(p)
	return ok && m.Grants() != nil
}

// memberEntityAllowed returns the test of whether member p may see and
// control an entity now, or nil when they may see none. The registry's
// current tier and area decide (an entity the owner moved to the locked
// tier, or out of a granted area, stops being granted at once); an entity
// the registry does not know is not granted.
func (g *Gateway) memberEntityAllowed(p principal.Principal) func(string) bool {
	h := g.homeEntities
	if h == nil {
		return nil
	}
	m, ok := g.memberHomeMember(p)
	if !ok {
		return nil
	}
	grants := m.Grants()
	if grants == nil {
		return nil
	}
	return func(id string) bool {
		e, ok := h.reg.Get(id)
		if !ok {
			return false
		}
		allowed, byArea := grants.Match(e)
		if allowed && byArea {
			g.noteAreaGrant(p, id, e.AreaID)
		}
		return allowed
	}
}

// memberViewAllowed is what member p's home view asks about each node:
// memberEntityAllowed for devices, the member's cameras switch for camera
// nodes (surface.CameraGrant), and whether p may be shown the plugin tiles
// the owner shares with the household (surface.PluginTileGrant): not a
// guest. Nil when they may see none of these.
func (g *Gateway) memberViewAllowed(p principal.Principal) func(string) bool {
	entity, cameras, plugins := g.memberEntityAllowed(p), g.memberCamerasOn(p), g.memberSeesPluginTiles(p)
	if !cameras && !plugins {
		return entity
	}
	return func(id string) bool {
		switch id {
		case surface.CameraGrant:
			return cameras
		case surface.PluginTileGrant:
			return plugins
		case surface.RecordingsGrant:
			return g.memberRecordingsOn(p)
		}
		return entity != nil && entity(id)
	}
}

// memberSeesPluginTiles reports whether p is a member of the household, and
// not a guest, who may act now and has home on.
func (g *Gateway) memberSeesPluginTiles(p principal.Principal) bool {
	m, ok := g.memberHomeMember(p)
	return ok && m.Kind != members.KindGuest
}

// noteAreaGrant reports, once per member and device, that an area grant
// covers a device it did not cover before (a device moved into the area,
// or a new one): an owner-visible audit line and a warning. The record is
// kept in the member's ledger (members.Store.NoteAreaCovered); this
// in-memory set only spares the ledger the hot path.
func (g *Gateway) noteAreaGrant(p principal.Principal, entity, areaID string) {
	key := p.ID + "\x00" + entity
	if _, seen := g.memberHome.areaSeen.Load(key); seen {
		return
	}
	isNew, err := g.members.NoteAreaCovered(p.ID, entity)
	if err != nil {
		return // asked again next time
	}
	g.memberHome.areaSeen.Store(key, struct{}{})
	if !isNew {
		return
	}
	g.logger.Warn("members: an area grant now covers a device; check it is one this member should control",
		"component", "home", "principal", p.ID, "entity", entity, "area_id", areaID)
	g.auditMember(members.Event{Event: members.EventAreaGrant, Principal: p.ID, Item: entity, Action: areaID})
}

// memberAdmit is the Request.Admit of a member's command: checked right
// before it would run, the member may still act, the entity is still
// granted (its tier or area may have changed since the shown set was
// computed: answered not_shown, as if never granted), and the member's
// hourly command limit has room.
func (g *Gateway) memberAdmit(p principal.Principal, entity string) func() error {
	return func() error {
		m, err := g.memberFor(p)
		if err != nil {
			return err
		}
		if allowed := g.memberEntityAllowed(p); allowed == nil || !allowed(entity) {
			return &entities.Error{Code: entities.CodeNotShown, Msg: entity + " is not granted to " + p.ID}
		}
		return g.members.AdmitEntityCommand(m)
	}
}

// memberHomeOp is member p's home snapshot as clients are sent it: empty
// when the member may not have one now. Callers hold memberHome.mu.
func (g *Gateway) memberHomeOp(p principal.Principal) *surface.Op {
	op := &surface.Op{Op: surface.OpSnapshot}
	if g.surface != nil && g.memberHomeOn(p) {
		view, err := g.surface.MemberHomeView(p.ID, g.memberViewAllowed(p))
		if err != nil {
			g.logger.Warn("member home: the owner's shared tiles are unavailable", "principal", p.ID, "error", err)
		}
		if view != nil {
			op = view
		}
	}
	op.Rev = g.memberHome.nextRev(p.ID)
	return op
}

// sendMemberHome sends the client its member home screen (hello,
// surface_sync, a registry change).
func (g *Gateway) sendMemberHome(client *Client) {
	if !client.MemberHomeCapable() {
		return
	}
	g.memberHome.mu.Lock()
	defer g.memberHome.mu.Unlock()
	g.sendToClient(client, homeOpMessage(flapOp(client, healthOp(client, mediaOp(client, richOp(client, layoutOp(client, compactOp(client, barsOp(client, formsOp(client, g.wallOp(client, g.memberListForm(client, memberPagesOp(client, g.memberHomeOp(client.TurnPrincipal()))))))))))))))
}

// deliverMemberHome sends member pid's home screen to every one of their
// home clients and returns how many were sent it. It is the hub's
// MemberHomeDeliverer: called with no hub lock held.
func (g *Gateway) deliverMemberHome(pid string) int {
	g.noteEntityHomeChanged()
	return g.sendMemberHomes(func(p principal.Principal) bool { return p.ID == pid })
}

// sendMemberHomes sends every member home client whose principal match
// accepts its home screen, one snapshot per member.
func (g *Gateway) sendMemberHomes(match func(principal.Principal) bool) int {
	if g.ws == nil {
		return 0
	}
	g.ws.ClientMu.RLock()
	var targets []*Client
	for _, c := range g.ws.Clients {
		if c.MemberHomeCapable() && match(c.TurnPrincipal()) {
			targets = append(targets, c)
		}
	}
	g.ws.ClientMu.RUnlock()
	if len(targets) == 0 {
		return 0
	}
	g.memberHome.mu.Lock()
	defer g.memberHome.mu.Unlock()
	// One snapshot per member and form: as stored, flapboards as text, health nodes as
	// nodes every client knows, media nodes so.
	type form struct {
		id       string
		flap     bool
		health   bool
		media    bool
		rich     bool
		layout   bool
		compact  bool
		bars     bool
		forms    bool
		list     bool
		journal  bool
		sheets   string // the sheets it holds open
		wall     bool
		pages    bool
		timeline bool
		house    bool
	}
	ops := map[string]*surface.Op{}
	msgs := map[form]interface{}{}
	for _, c := range targets {
		p := c.TurnPrincipal()
		held := g.heldSheets(c)
		sort.Strings(held)
		f := form{id: p.ID, list: c.ListCapable(), journal: c.JournalCapable(), sheets: strings.Join(held, " "), flap: c.FlapCapable(), health: c.HealthCapable(), media: c.MediaNodesCapable(), rich: c.RichCapable(), layout: c.LayoutCapable(), compact: c.CompactCapable(), bars: c.BarsCapable(), forms: c.FormsCapable(), wall: c.CameraWallCapable(), pages: c.HomePagesCapable(), timeline: c.CameraEventsDeclared(), house: c.HouseCapable()}
		msg, ok := msgs[f]
		if !ok {
			op, built := ops[p.ID]
			if !built {
				op = g.memberHomeOp(p)
				ops[p.ID] = op
			}
			msg = homeOpMessage(flapOp(c, healthOp(c, mediaOp(c, richOp(c, layoutOp(c, compactOp(c, barsOp(c, formsOp(c, g.wallOp(c, g.memberListForm(c, memberPagesOp(c, op))))))))))))
			msgs[f] = msg
		}
		g.sendToClient(c, msg)
	}
	return len(targets)
}

// noteSharedHomeChanged is the hub's shared notifier: an owner change
// touched a shared tile. It is called under the hub's home lock, so the
// sends run on their own goroutine; a burst of changes costs one send
// per member client.
func (g *Gateway) noteSharedHomeChanged() {
	if !g.memberHome.pending.CompareAndSwap(false, true) {
		return
	}
	g.goSafe("member_home_shared", nil, func() {
		g.memberHome.pending.Store(false)
		g.noteEntityHomeChanged()
		g.sendMemberHomes(func(principal.Principal) bool { return true })
	})
}

// handleMemberDismiss closes one of the member's own tiles. A shared tile
// is the owner's: the client hides it on its own, the gateway keeps it.
func (g *Gateway) handleMemberDismiss(client *Client, msg *protocol.SurfaceDismiss) {
	p := client.TurnPrincipal()
	if !g.memberHomeOn(p) {
		g.sendErrorToClient(client, "", "forbidden", "This connection cannot change the home screen")
		return
	}
	if strings.HasPrefix(msg.WidgetID, surface.SharedTilePrefix) {
		g.sendReadOnly(client, msg.WidgetID, "That tile is shared by the owner and cannot be closed here; hide it on this device instead")
		return
	}
	if _, err := g.surface.DismissMemberHome(p.ID, msg.WidgetID); err != nil {
		g.sendMemberHome(client)
	}
}

// sendReadOnly refuses a change to the shared tile widgetID, naming it so
// a client can tell which tile to hide or reset.
func (g *Gateway) sendReadOnly(client *Client, widgetID, message string) {
	now := time.Now()
	g.sendToClient(client, &protocol.ErrorResponse{
		BaseMessage: protocol.BaseMessage{Type: protocol.TypeErrorResponse, ID: fmt.Sprintf("err_%d", now.UnixNano()), Timestamp: now},
		Code:        "read_only",
		Message:     message,
		WidgetID:    widgetID,
	})
}

// handleMemberCheck ticks a checklist item on one of the member's own
// tiles. Shared tiles are read-only.
func (g *Gateway) handleMemberCheck(client *Client, msg *protocol.SurfaceCheck) {
	p := client.TurnPrincipal()
	if !g.memberHomeOn(p) {
		g.sendErrorToClient(client, "", "forbidden", "This connection cannot change the home screen")
		return
	}
	if strings.HasPrefix(msg.WidgetID, surface.SharedTilePrefix) {
		g.sendReadOnly(client, msg.WidgetID, "That tile is shared by the owner and is read-only")
		return
	}
	if _, _, err := g.surface.CheckMemberHome(p.ID, msg.WidgetID, msg.ItemID, msg.Done); err != nil {
		g.sendMemberHome(client)
	}
}

// memberHomeStore keeps members' home tiles in surface_home_widgets, one
// row per tile with the member's principal. The table's primary key is the
// tile id, shared with the owner's rows, so a member's row is stored under
// "<principal>:<tile id>" (':' is not allowed in a tile id, so it never
// equals an owner's id or another member's). It is a surface.Persister
// keyed by principal id.
type memberHomeStore struct {
	db func() *sql.DB
}

func memberRowPrefix(pid string) (string, error) {
	if _, err := principal.Member(pid); err != nil {
		return "", fmt.Errorf("member home: %w", err)
	}
	return pid + ":", nil
}

// SaveSurface replaces member pid's tiles with snap's widgets.
func (s memberHomeStore) SaveSurface(pid string, snap *surface.Op) error {
	prefix, err := memberRowPrefix(pid)
	if err != nil {
		return err
	}
	db := s.db()
	if db == nil {
		return errors.New("the gateway database is not open")
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM surface_home_widgets WHERE principal = ?`, pid); err != nil {
		return err
	}
	for _, w := range snap.Widgets {
		root, err := json.Marshal(w.Root)
		if err != nil {
			return fmt.Errorf("tile %s: %w", w.ID, err)
		}
		fields, err := encodeFields(w.Fields)
		if err != nil {
			return fmt.Errorf("tile %s: %w", w.ID, err)
		}
		hidden := 0
		if w.Hidden {
			hidden = 1
		}
		var refresh surface.Refresh
		if w.Refresh != nil {
			refresh = *w.Refresh
		}
		if _, err := tx.Exec(`INSERT INTO surface_home_widgets
			(id, title, ord, hidden, updated_at, root, span, page, fields, principal, size, dismissed, refresh_every, refresh_instructions)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			prefix+w.ID, w.Title, w.Order, hidden, w.UpdatedAt, string(root), w.Span, w.Page, fields, pid,
			surface.EncodeTileSize(w.Size), w.Dismissed, refresh.Every, refresh.Instructions); err != nil {
			return fmt.Errorf("tile %s: %w", w.ID, err)
		}
	}
	return tx.Commit()
}

// LoadSurface returns member pid's tiles, or nil when they have none.
func (s memberHomeStore) LoadSurface(pid string) (*surface.Op, error) {
	prefix, err := memberRowPrefix(pid)
	if err != nil {
		return nil, err
	}
	db := s.db()
	if db == nil {
		return nil, errors.New("the gateway database is not open")
	}
	rows, err := db.Query(`SELECT id, title, ord, hidden, updated_at, root, span, page, fields, size, dismissed, refresh_every, refresh_instructions
		FROM surface_home_widgets WHERE principal = ? ORDER BY id`, pid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	op := &surface.Op{Op: surface.OpSnapshot}
	for rows.Next() {
		var (
			w      surface.Widget
			hidden int
			root   string
			page   sql.NullString
			fields sql.NullString
			size   string
			r      surface.Refresh
		)
		if err := rows.Scan(&w.ID, &w.Title, &w.Order, &hidden, &w.UpdatedAt, &root, &w.Span, &page, &fields, &size, &w.Dismissed, &r.Every, &r.Instructions); err != nil {
			return nil, err
		}
		id, ok := strings.CutPrefix(w.ID, prefix)
		if !ok || json.Unmarshal([]byte(root), &w.Root) != nil {
			continue // one unreadable tile must not take the home down
		}
		w.ID, w.Slot, w.Hidden = id, surface.HomeScope, hidden != 0
		w.Page, w.Fields = page.String, decodeFields(fields)
		if ts, err := surface.DecodeTileSize(size); err == nil {
			w.SetBaseSize(ts) // one that cannot be read is no limit
		}
		if r.Every != "" {
			w.Refresh = &r
		}
		op.Widgets = append(op.Widgets, &w)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(op.Widgets) == 0 {
		return nil, nil
	}
	return op, nil
}

// DeleteSurface forgets member pid's tiles.
func (s memberHomeStore) DeleteSurface(pid string) error {
	if _, err := memberRowPrefix(pid); err != nil {
		return err
	}
	db := s.db()
	if db == nil {
		return errors.New("the gateway database is not open")
	}
	_, err := db.Exec(`DELETE FROM surface_home_widgets WHERE principal = ?`, pid)
	return err
}

// memberWatchEvery is how often watchMembers checks members' connections.
const memberWatchEvery = time.Second

// watchMembers checks every member connection each second until ctx ends
// (checkMemberConnections). It does nothing while no member is connected.
func (g *Gateway) watchMembers(ctx context.Context) {
	t := time.NewTicker(memberWatchEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			g.runSafe("member_watch", nil, g.checkMemberConnections)
		}
	}
}

// checkMemberConnections closes the connection of every member who may no
// longer act (disabled, removed, expired: the token re-check would take
// up to 30 s), and sends a member whose home was switched off one empty
// home snapshot. Expiry changes nothing on disk, so this is the check
// that notices it. Then it keeps clients' gateway_info and household
// frames current (checkClientWire).
func (g *Gateway) checkMemberConnections() {
	if g.ws == nil {
		return
	}
	g.ws.ClientMu.RLock()
	var mem []*Client
	for _, c := range g.ws.Clients {
		if c.TurnPrincipal().IsMember() && !c.Gone() {
			mem = append(mem, c)
		}
	}
	g.ws.ClientMu.RUnlock()
	for _, c := range mem {
		if g.memberRefusal(c.TurnPrincipal()) != nil {
			// The home goes out empty first (queued before the close, so a
			// client that reads it clears its screen), then the
			// connection is closed.
			g.sendMemberHome(c)
			g.wsMemberGone(c)
			continue
		}
		if !c.MemberHomeCapable() {
			continue
		}
		off := !g.memberHomeOn(c.TurnPrincipal())
		c.mu.Lock()
		send := off && !c.memberHomeEmptied
		c.memberHomeEmptied = off
		c.mu.Unlock()
		if send {
			g.sendMemberHome(c)
			g.sendViews(c)
		}
	}
	// Members' plugin tiles follow what each has now.
	g.syncMemberTiles()
	// gateway_info, shared frames and mutes after household changes.
	g.checkClientWire()
}

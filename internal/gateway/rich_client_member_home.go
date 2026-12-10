package gateway

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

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
// device filtered to the member's grants. The owner's home screen, pages,
// saved views and tile refresh jobs are never sent to, listed for or
// changed by a member: they stay on the owner's paths, which check
// Client.HomeCapable (owner connections only).
//
// A member home is always sent whole, as a home-scope snapshot with a
// gateway-wide increasing rev: it is small, and it mixes the member's
// tiles with views of the owner's, which change independently.

// memberHomeSender serializes member home sends: each snapshot is computed
// and queued under mu, so a client never receives an older home after a
// newer one.
type memberHomeSender struct {
	mu  sync.Mutex
	rev atomic.Uint64
	// pending coalesces the sends a burst of shared-tile changes asks for.
	pending atomic.Bool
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
	hub.SetSharedNotifier(g.noteSharedHomeChanged)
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
		return ok && grants.Allows(id, e.Area, e.Tier)
	}
}

// memberHomeOp is member p's home snapshot as clients are sent it: empty
// when the member may not have one now.
func (g *Gateway) memberHomeOp(p principal.Principal) *surface.Op {
	op := &surface.Op{Op: surface.OpSnapshot}
	if g.surface != nil && g.memberHomeOn(p) {
		view, err := g.surface.MemberHomeView(p.ID, g.memberEntityAllowed(p))
		if err != nil {
			g.logger.Warn("member home: the owner's shared tiles are unavailable", "principal", p.ID, "error", err)
		}
		if view != nil {
			op = view
		}
	}
	op.Rev = g.memberHome.rev.Add(1)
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
	g.sendToClient(client, homeOpMessage(g.memberHomeOp(client.TurnPrincipal())))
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
	msgs := map[string]interface{}{}
	for _, c := range targets {
		p := c.TurnPrincipal()
		msg, ok := msgs[p.ID]
		if !ok {
			msg = homeOpMessage(g.memberHomeOp(p))
			msgs[p.ID] = msg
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
		g.sendErrorToClient(client, "", "read_only", "That tile is shared by the owner and cannot be closed here; hide it on this device instead")
		return
	}
	if _, err := g.surface.DismissMemberHome(p.ID, msg.WidgetID); err != nil {
		g.sendMemberHome(client)
	}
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
		g.sendErrorToClient(client, "", "read_only", "That tile is shared by the owner and is read-only")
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
		hidden := 0
		if w.Hidden {
			hidden = 1
		}
		if _, err := tx.Exec(`INSERT INTO surface_home_widgets
			(id, title, ord, hidden, updated_at, root, span, principal)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			prefix+w.ID, w.Title, w.Order, hidden, w.UpdatedAt, string(root), w.Span, pid); err != nil {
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
	rows, err := db.Query(`SELECT id, title, ord, hidden, updated_at, root, span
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
		)
		if err := rows.Scan(&w.ID, &w.Title, &w.Order, &hidden, &w.UpdatedAt, &root, &w.Span); err != nil {
			return nil, err
		}
		id, ok := strings.CutPrefix(w.ID, prefix)
		if !ok || json.Unmarshal([]byte(root), &w.Root) != nil {
			continue // one unreadable tile must not take the home down
		}
		w.ID, w.Slot, w.Hidden = id, surface.HomeScope, hidden != 0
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

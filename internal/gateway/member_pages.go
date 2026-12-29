package gateway

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"conduit/internal/database"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// Members' home pages and saved views (surface/home_member_pages.go,
// surface/views_member.go; docs/rich-client.md "Member home screen and
// devices"): their storage in the gateway DB (migration 36) and the frames
// of a member's client about them. Whose they are comes from the
// connection's principal and nothing in a frame.

func (g *Gateway) initMemberPages(hub *surface.Hub) {
	db := func() *sql.DB {
		if g.sessions == nil {
			return nil
		}
		return g.sessions.DB()
	}
	hub.SetMemberLayoutPersister(memberLayoutStore{db: db})
	hub.SetMemberSees(func(pid string) func(string) bool {
		p, err := principal.Member(pid)
		if err != nil {
			return nil
		}
		return g.memberViewAllowed(p)
	})
	hub.SetMemberViews(
		func(pid string) surface.ViewPersister { return memberViewStore{db: db, pid: pid} },
		g.deliverMemberViews,
		func(pid string, names []string) {
			g.logger.Warn("a member's saved views were left out: their scene no longer validates",
				"principal", pid, "count", len(names))
		})
}

// deliverMemberViews sends member pid's list to their own clients. Called
// with their views lock held; sendToClient never blocks.
func (g *Gateway) deliverMemberViews(pid string, list []surface.ViewSummary) {
	if g.ws == nil {
		return
	}
	g.ws.ClientMu.RLock()
	var targets []*Client
	for _, c := range g.ws.Clients {
		if p := c.TurnPrincipal(); p.IsMember() && p.ID == pid && c.ViewsCapable() {
			targets = append(targets, c)
		}
	}
	g.ws.ClientMu.RUnlock()
	for _, c := range targets {
		g.sendToClient(c, viewsMessage(list))
	}
}

// memberViewList is member p's list as their client is sent it: empty while
// their home screen is off.
func (g *Gateway) memberViewList(p principal.Principal) []surface.ViewSummary {
	if !g.memberHomeOn(p) {
		return nil
	}
	views, err := g.surface.MemberViews(p.ID)
	if err != nil {
		return nil
	}
	list, err := views.ViewSummaries()
	if err != nil {
		g.logger.Warn("a member's saved views are unavailable", "principal", p.ID, "error", err)
	}
	return list
}

// showCanvasView shows view name in session key for client: one of the
// owner's views, or of the member's own.
func (g *Gateway) showCanvasView(client *Client, key, name string) (*surface.View, error) {
	p := client.TurnPrincipal()
	if !p.IsMember() {
		_, v, err := g.surface.ShowCanvasView(g.lifecycleCtx(), key, name, nil)
		return v, err
	}
	views, err := g.surface.MemberViews(p.ID)
	if err != nil {
		return nil, err
	}
	_, v, err := views.ShowCanvasView(principal.With(g.lifecycleCtx(), p), key, name, nil)
	return v, err
}

// handleMemberPlace moves a tile of the member's own home, as
// handleSurfacePlace does for the owner. It is always answered, by the home
// screen as it then is.
func (g *Gateway) handleMemberPlace(client *Client, msg *protocol.SurfacePlace) {
	p := client.TurnPrincipal()
	if !g.memberHomeOn(p) {
		g.sendErrorToClient(client, "", "forbidden", "This connection cannot change the home screen")
		return
	}
	if (msg.Scope != "" && msg.Scope != surface.HomeScope) || !surface.ValidID(msg.WidgetID) || !surface.ValidPageID(msg.Page) ||
		len(msg.OrderIDs) > surface.MaxReorderIDs {
		g.sendErrorToClient(client, "", "invalid_request", "Malformed tile or page id")
		return
	}
	at := surface.Placement{ID: msg.WidgetID, Page: msg.Page, ByUser: true}
	if client.LayoutCapable() {
		at.Column = msg.Column
	}
	res, err := g.surface.PlaceMemberHome(p.ID, at, msg.OrderIDs)
	g.answerMemberLayout(client, res, err)
}

// handleMemberReset gives a tile, or a page's tiles, back their own places.
func (g *Gateway) handleMemberReset(client *Client, msg *protocol.SurfaceReset) {
	p := client.TurnPrincipal()
	if !g.memberHomeOn(p) {
		g.sendErrorToClient(client, "", "forbidden", "This connection cannot change the home screen")
		return
	}
	if (msg.Scope != "" && msg.Scope != surface.HomeScope) || (msg.WidgetID == "") == (msg.Page == "") ||
		(msg.WidgetID != "" && !surface.ValidID(msg.WidgetID)) || (msg.Page != "" && !surface.ValidPageID(msg.Page)) {
		g.sendErrorToClient(client, "", "invalid_request", "Name either widget_id or page")
		return
	}
	res, err := g.surface.ResetMemberHome(p.ID, msg.WidgetID, msg.Page)
	g.answerMemberLayout(client, res, err)
}

// answerMemberLayout sends the home screen when the change itself did not.
func (g *Gateway) answerMemberLayout(client *Client, res *surface.Result, err error) {
	if err != nil || res.Unchanged {
		g.sendMemberHome(client)
		return
	}
	for _, w := range res.Warnings {
		g.logger.Warn("a member's home was rearranged", "principal", client.TurnPrincipal().ID, "warning", w)
	}
}

// memberPagesOp is a member home as client takes it: with pages when it
// declared them.
func memberPagesOp(client *Client, op *surface.Op) *surface.Op {
	if client.HomePagesCapable() {
		return op
	}
	return surface.WithoutPages(op)
}

// memberLayoutStore keeps members' pages and tile places.
type memberLayoutStore struct{ db func() *sql.DB }

func (s memberLayoutStore) LoadMemberLayout(pid string) (*surface.MemberLayout, error) {
	db := s.db()
	if db == nil {
		return nil, errors.New("the gateway database is not open")
	}
	var raw string
	err := db.QueryRow(`SELECT layout FROM surface_member_home WHERE principal = ?`, pid).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var l surface.MemberLayout
	if err := json.Unmarshal([]byte(raw), &l); err != nil {
		return nil, err
	}
	return &l, nil
}

func (s memberLayoutStore) SaveMemberLayout(pid string, l *surface.MemberLayout) error {
	if _, err := principal.Member(pid); err != nil {
		return err
	}
	db := s.db()
	if db == nil {
		return errors.New("the gateway database is not open")
	}
	raw, err := json.Marshal(l)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO surface_member_home (principal, layout, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(principal) DO UPDATE SET layout = excluded.layout, updated_at = excluded.updated_at`,
		pid, string(raw), database.FormatStoredTime(time.Now()))
	return err
}

// memberViewStore keeps one member's saved views: every statement names
// the member.
type memberViewStore struct {
	db  func() *sql.DB
	pid string
}

func (s memberViewStore) open() (*sql.DB, error) {
	if _, err := principal.Member(s.pid); err != nil {
		return nil, err
	}
	db := s.db()
	if db == nil {
		return nil, errors.New("the gateway database is not open")
	}
	return db, nil
}

func (s memberViewStore) LoadViews() ([]*surface.View, error) {
	db, err := s.open()
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT name, body FROM surface_member_views WHERE principal = ? ORDER BY name`, s.pid)
	if err != nil {
		return nil, err
	}
	return scanViews(rows)
}

func (s memberViewStore) SaveView(v *surface.View) error {
	db, err := s.open()
	if err != nil {
		return err
	}
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO surface_member_views (principal, name, kind, description, body, updated_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(principal, name) DO UPDATE SET kind = excluded.kind, description = excluded.description,
			body = excluded.body, updated_at = excluded.updated_at`,
		s.pid, v.Name, v.Kind, v.Description, string(body), v.UpdatedAt)
	return err
}

func (s memberViewStore) DeleteView(name string) error {
	db, err := s.open()
	if err != nil {
		return err
	}
	_, err = db.Exec(`DELETE FROM surface_member_views WHERE principal = ? AND name = ?`, s.pid, name)
	return err
}

package gateway

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// Saved views (surface/views*.go). This file gives the hub its storage in
// the gateway DB (surface_views, migration 20), tells owner clients that
// declared surface.views.v1 the list, and opens a canvas view for such a
// client (surface_view_show, answered by surface_view_shown or an error).
// Opening a view never runs the agent, so it costs no tokens; fresh data
// comes from asking the agent, which calls Canvas show with data. Clients
// without the capability are sent nothing new.

func (g *Gateway) initSurfaceViews(hub *surface.Hub) {
	hub.SetViewPersister(viewStore{db: func() *sql.DB {
		if g.sessions == nil {
			return nil
		}
		return g.sessions.DB()
	}})
	hub.SetViewsNotifier(g.deliverViews)
	hub.SetViewLoadWarner(func(names []string) {
		g.logger.Warn("saved views were left out: their scene no longer validates or a field's node is gone",
			"views", names)
	})
}

// ViewsCapable reports whether the client is told saved views: the owner's
// surface connections, and a member's, of their own, while their home is on
// (handleClientHello).
func (c *Client) ViewsCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.views
}

func (c *Client) setViewsCapable(v bool) {
	c.mu.Lock()
	c.views = v
	c.mu.Unlock()
}

func viewsMessage(list []surface.ViewSummary) *protocol.SurfaceViews {
	if list == nil {
		list = []surface.ViewSummary{}
	}
	now := time.Now()
	return &protocol.SurfaceViews{
		BaseMessage: protocol.BaseMessage{
			Type:      protocol.TypeSurfaceViews,
			ID:        fmt.Sprintf("sv_%d", now.UnixNano()),
			Timestamp: now,
		},
		Views: list,
	}
}

// deliverViews sends the list to every client told the views. It is called
// with the hub's views lock held; sendToClient never blocks.
func (g *Gateway) deliverViews(list []surface.ViewSummary) {
	if g.ws == nil {
		return
	}
	g.ws.ClientMu.RLock()
	targets := make([]*Client, 0, 2)
	for _, c := range g.ws.Clients {
		// The owner's list: a member's client is told its own person's
		// (deliverMemberViews).
		if c.Owner && c.ViewsCapable() {
			targets = append(targets, c)
		}
	}
	g.ws.ClientMu.RUnlock()
	if len(targets) == 0 {
		return
	}
	msg := viewsMessage(list)
	for _, c := range targets {
		g.sendToClient(c, msg)
	}
}

// sendViews sends the current list to one client that is told the views.
func (g *Gateway) sendViews(client *Client) {
	if g.surface == nil || !client.ViewsCapable() {
		return
	}
	if p := client.TurnPrincipal(); p.IsMember() {
		g.sendToClient(client, viewsMessage(g.memberViewList(p)))
		return
	}
	list, err := g.surface.ViewSummaries()
	if err != nil {
		g.logger.Warn("saved views unavailable", "error", err)
	}
	g.sendToClient(client, viewsMessage(list))
}

// handleSurfaceViewShow sets a session's canvas from a saved canvas view,
// with the view's latest saved data, because the user opened it in the
// client. No agent turn is started. Every frame gets exactly one reply,
// carrying its request_id: surface_view_shown, or an error_response whose
// code tells the client what to do (docs/rich-client.md, Saved views).
//
// The session must be named: unlike surface_sync, an empty key is not the
// connection's active session, because a client showing several sessions
// cannot know which one the gateway thinks is active. The requester is made
// to watch the session (as session_switch watch does) before the canvas is
// applied, so the canvas.set reaches it and is queued before the reply.
func (g *Gateway) handleSurfaceViewShow(client *Client, msg *protocol.SurfaceViewShow) {
	reqID := ""
	if protocol.ValidEntityRequestID(msg.RequestID) {
		reqID = msg.RequestID
	}
	fail := func(code, text string) {
		g.sendViewShowError(client, reqID, msg.SessionKey, code, text)
	}
	if p := client.TurnPrincipal(); g.surface == nil || !client.ViewsCapable() || (p.IsMember() && !g.memberHomeOn(p)) {
		fail("views_not_allowed", "This connection cannot open saved views")
		return
	}
	// Request ids follow entity_command's rules: 1-64 of A-Z a-z 0-9 _ . : -.
	if msg.RequestID != "" && reqID == "" {
		fail("invalid_request", "Malformed request id")
		return
	}
	if !surface.ValidViewName(msg.Name) {
		fail("invalid_request", "Malformed view name")
		return
	}
	key := msg.SessionKey
	if key == "" {
		fail("no_session", "A session key is required to show a view")
		return
	}
	if !g.surfaceSessionAllowed(client, key) {
		fail("forbidden", "This token cannot access that session")
		return
	}
	if !client.watchIfRoom(key) {
		fail("view_not_shown", "Too many sessions are open on this connection")
		g.logger.Info("saved view not shown: watch limit", "client_id", client.ID, "view", msg.Name, "session_key", key)
		g.sendViews(client)
		return
	}
	view, err := g.showCanvasView(client, key, msg.Name)
	if err != nil {
		// The session stays open on the connection: the client asked to
		// show something there, and closing it again could close it under
		// another open of the same session that is still in flight.
		if errors.Is(err, surface.ErrViewNotFound) {
			fail("view_not_found", "There is no saved canvas view of that name")
		} else {
			fail("view_not_shown", "That view cannot be shown")
		}
		g.logger.Info("saved view not shown", "client_id", client.ID, "view", msg.Name, "error", err)
		g.sendViews(client)
		return
	}
	// Hub.Apply delivered the canvas.set synchronously to every watching
	// connection, this one included, so the reply follows it in order.
	now := time.Now()
	g.sendToClient(client, &protocol.SurfaceViewShown{
		BaseMessage: protocol.BaseMessage{
			Type:      protocol.TypeSurfaceViewShown,
			ID:        fmt.Sprintf("vsd_%d", now.UnixNano()),
			Timestamp: now,
		},
		RequestID:  reqID,
		Name:       view.Name,
		SessionKey: key,
	})
	g.logger.Info("saved view opened by the user", "client_id", client.ID, "view", view.Name, "session_key", key)
}

// sendViewShowError answers a surface_view_show with an error that echoes
// its request id (when usable) and session key as sent.
func (g *Gateway) sendViewShowError(client *Client, requestID, sessionKey, code, message string) {
	now := time.Now()
	g.sendToClient(client, &protocol.ErrorResponse{
		BaseMessage: protocol.BaseMessage{
			Type:      protocol.TypeErrorResponse,
			ID:        fmt.Sprintf("err_%d", now.UnixNano()),
			Timestamp: now,
		},
		SessionKey: sessionKey,
		Code:       code,
		Message:    message,
		RequestID:  requestID,
	})
}

// viewStore keeps the saved views in surface_views (migration 20): one row
// per view, the whole view as JSON in body.
type viewStore struct {
	db func() *sql.DB
}

func (s viewStore) open() (*sql.DB, error) {
	db := s.db()
	if db == nil {
		return nil, errors.New("the gateway database is not open")
	}
	return db, nil
}

func (s viewStore) LoadViews() ([]*surface.View, error) {
	db, err := s.open()
	if err != nil {
		return nil, err
	}
	rows, err := db.Query(`SELECT name, body FROM surface_views ORDER BY name`)
	if err != nil {
		return nil, err
	}
	return scanViews(rows)
}

// scanViews reads (name, body) rows into views and closes them.
func scanViews(rows *sql.Rows) ([]*surface.View, error) {
	defer rows.Close()
	var out []*surface.View
	for rows.Next() {
		var name, body string
		if err := rows.Scan(&name, &body); err != nil {
			return nil, err
		}
		var v surface.View
		if err := json.Unmarshal([]byte(body), &v); err != nil {
			// One unreadable row must not take every view down; the hub
			// drops and reports a view whose name does not validate.
			v = surface.View{Name: name}
		}
		v.Name = name
		out = append(out, &v)
	}
	return out, rows.Err()
}

func (s viewStore) SaveView(v *surface.View) error {
	db, err := s.open()
	if err != nil {
		return err
	}
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO surface_views (name, kind, description, body, updated_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET kind = excluded.kind, description = excluded.description,
			body = excluded.body, updated_at = excluded.updated_at`,
		v.Name, v.Kind, v.Description, string(body), v.UpdatedAt)
	return err
}

func (s viewStore) DeleteView(name string) error {
	db, err := s.open()
	if err != nil {
		return err
	}
	_, err = db.Exec(`DELETE FROM surface_views WHERE name = ?`, name)
	return err
}

// encodeFields is a tile's fields as stored in surface_home_widgets.fields:
// NULL for none.
func encodeFields(fields []surface.Field) (interface{}, error) {
	if len(fields) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	return string(raw), nil
}

// decodeFields reads surface_home_widgets.fields; an unreadable value is
// no fields (the tile itself is kept).
func decodeFields(v sql.NullString) []surface.Field {
	if !v.Valid || v.String == "" {
		return nil
	}
	var out []surface.Field
	if json.Unmarshal([]byte(v.String), &out) != nil {
		return nil
	}
	return out
}

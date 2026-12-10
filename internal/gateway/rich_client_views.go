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
// client (surface_view_show). Opening a view never runs the agent, so it
// costs no tokens; fresh data comes from asking the agent, which calls
// Canvas show with data. Clients without the capability are sent nothing
// new.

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

// ViewsCapable reports whether the client is told the saved views. Only
// owner surface connections are (handleClientHello).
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
		if c.ViewsCapable() {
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
	list, err := g.surface.ViewSummaries()
	if err != nil {
		g.logger.Warn("saved views unavailable", "error", err)
	}
	g.sendToClient(client, viewsMessage(list))
}

// handleSurfaceViewShow sets a session's canvas from a saved canvas view,
// with the view's latest saved data, because the user opened it in the
// client. No agent turn is started. The session is resolved and checked
// exactly as for surface_sync and surface_event (surfaceSessionFor): an
// owner connection may name any session, another token only its own. An
// unknown view is answered with an error and the current list.
func (g *Gateway) handleSurfaceViewShow(client *Client, msg *protocol.SurfaceViewShow) {
	if g.surface == nil {
		return
	}
	if !client.ViewsCapable() {
		g.sendErrorToClient(client, "", "forbidden", "This connection cannot open saved views")
		return
	}
	if !surface.ValidViewName(msg.Name) {
		g.sendErrorToClient(client, "", "invalid_request", "Malformed view name")
		return
	}
	key, ok := g.surfaceSessionFor(client, msg.SessionKey)
	if !ok {
		return
	}
	if key == "" {
		g.sendErrorToClient(client, "", "invalid_request", "No session to show the view in")
		return
	}
	_, view, err := g.surface.ShowCanvasView(g.lifecycleCtx(), key, msg.Name, nil)
	if err != nil {
		g.sendErrorToClient(client, key, "invalid_request", "That view cannot be shown")
		g.logger.Info("saved view not shown", "client_id", client.ID, "view", msg.Name, "error", err)
		g.sendViews(client)
		return
	}
	g.logger.Info("saved view opened by the user", "client_id", client.ID, "view", view.Name, "session_key", key)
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

package gateway

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// Saved views (surface/views*.go). This file gives the hub its storage in
// the gateway DB (surface_views, migration 20), tells owner clients that
// declared surface.views.v1 the list, opens a canvas view for such a
// client (surface_view_show) and starts the one background turn that
// refreshes it. Clients without the capability are sent nothing new.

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

// handleSurfaceViewShow sets a session's canvas from a saved canvas view
// because the user opened it in the client. No agent turn is involved in
// showing it; a view with refresh instructions then gets one background
// turn that fetches fresh data. An unknown view is answered with an error
// and the current list.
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
	g.logger.Info("saved view opened by the user", "client_id", client.ID, "view", msg.Name, "session_key", key)
	g.startViewRefresh(client, key, view)
}

// viewRefreshes holds the background view refreshes in flight, so a
// client opening a view again and again starts at most one turn per view
// and session at a time.
type viewRefreshes struct {
	mu      sync.Mutex
	running map[string]struct{}
}

func (r *viewRefreshes) begin(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running == nil {
		r.running = map[string]struct{}{}
	}
	if _, busy := r.running[key]; busy {
		return false
	}
	r.running[key] = struct{}{}
	return true
}

func (r *viewRefreshes) end(key string) {
	r.mu.Lock()
	delete(r.running, key)
	r.mu.Unlock()
}

// startViewRefresh runs one background turn in the session that fetches
// fresh data for a canvas view and shows it with Canvas show. The turn is
// non-interactive (approvals fail closed) and its reply goes nowhere.
func (g *Gateway) startViewRefresh(client *Client, sessionKey string, v *surface.View) {
	if v == nil || v.RefreshInstructions == "" || g.ai == nil || g.sessions == nil || g.draining() {
		return
	}
	slot := sessionKey + "\x00" + v.Name
	if !g.viewRefresh.begin(slot) {
		return
	}
	prompt := viewRefreshPrompt(v)
	g.goSafe("view_refresh", client, func() {
		defer g.viewRefresh.end(slot)
		session, err := g.sessions.GetSession(sessionKey)
		if err != nil || session == nil {
			g.logger.Warn("view refresh: session not found", "session_key", sessionKey, "view", v.Name)
			return
		}
		ctx, cancel := wakeTurnBudget(g.lifecycleCtx())
		defer cancel()
		res := g.turns().Run(ctx, TurnRequest{
			Session:              session,
			ChannelID:            session.ChannelID,
			UserID:               session.UserID,
			Text:                 prompt,
			StoreText:            "[view refresh] " + v.Name,
			NonInteractiveSource: surface.ViewRefreshSource,
			SkipReflection:       true,
		}, discardTurnSink{})
		if res != nil && res.Err != nil {
			g.logger.Warn("view refresh failed", "session_key", sessionKey, "view", v.Name, "error", res.Err)
		}
	})
}

// viewRefreshPrompt is what the background turn is asked to do. The
// instructions and field notes were written by the agent when it saved the
// view; the user's own text never reaches this prompt.
func viewRefreshPrompt(v *surface.View) string {
	return fmt.Sprintf(`Background refresh of the saved canvas view %q, which the user just opened on this conversation's canvas. Nobody is waiting for a reply.

What the view shows:
%s

Its fields: %s.

Do this:
1. Get the current data with your tools.
2. Call Canvas with action "show", name %q and data holding new values for the fields only, e.g. {"<field id>": {"value": "..."}}. Do not draw the canvas with set.
3. If the data cannot be fetched, leave the view as it is.

Do not message anyone. Finish with one short line saying what changed or why nothing did.`,
		v.Name, strings.ReplaceAll(v.RefreshInstructions, "\x00", ""), surface.FieldList(v.Fields), v.Name)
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

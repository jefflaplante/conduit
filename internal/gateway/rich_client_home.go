package gateway

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"conduit/internal/protocol"
	"conduit/internal/scheduler"
	"conduit/internal/surface"
)

// The home screen: tiles that belong to the gateway rather than to a
// session (surface/home.go). This file gives the hub its three gateway
// dependencies: storage in the gateway DB, delivery to owner clients, and
// the scheduler jobs behind tile refresh.

// homeRefreshJobPrefix starts the id of every tile refresh job.
const homeRefreshJobPrefix = "home-refresh-"

func (g *Gateway) initSurfaceHome(hub *surface.Hub) {
	hub.SetHomePersister(homeStore{db: func() *sql.DB {
		if g.sessions == nil {
			return nil
		}
		return g.sessions.DB()
	}})
	hub.SetHomeDeliverer(g.deliverHomeOp)
	hub.SetRefreshScheduler(homeRefresher{g: g})
}

// HomeCapable reports whether the client is shown the home screen.
func (c *Client) HomeCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.home
}

func (c *Client) setHomeCapable(v bool) {
	c.mu.Lock()
	c.home = v
	c.mu.Unlock()
}

func homeOpMessage(op *surface.Op) interface{} {
	msg := surfaceOpMessage("", op)
	msg.Scope = surface.HomeScope
	return msg
}

// deliverHomeOp sends a home op to every client that is shown the home
// screen, whatever session it is on.
func (g *Gateway) deliverHomeOp(op *surface.Op) int {
	if g.ws == nil {
		return 0
	}
	g.ws.ClientMu.RLock()
	targets := make([]*Client, 0, 2)
	for _, c := range g.ws.Clients {
		if c.HomeCapable() {
			targets = append(targets, c)
		}
	}
	g.ws.ClientMu.RUnlock()
	if len(targets) == 0 {
		return 0
	}
	msg := homeOpMessage(op)
	for _, c := range targets {
		g.sendToClient(c, msg)
	}
	return len(targets)
}

func (g *Gateway) sendHomeSnapshot(client *Client) {
	if g.surface == nil || !client.HomeCapable() {
		return
	}
	snap, err := g.surface.HomeSnapshot()
	if err != nil {
		g.logger.Warn("home screen unavailable", "error", err)
	}
	g.sendToClient(client, homeOpMessage(snap))
}

// handleSurfaceDismiss closes a home tile the user closed in the client.
// No agent turn is involved. A tile with a refresh schedule is hidden
// until its next refresh and keeps the schedule; any other tile is
// removed (Hub.DismissHome). Either way the change is saved and every
// client showing the home screen gets the op, the sender included.
func (g *Gateway) handleSurfaceDismiss(client *Client, msg *protocol.SurfaceDismiss) {
	if g.surface == nil {
		return
	}
	// The home screen is the owner's; HomeCapable is only ever true for an
	// owner connection (handleClientHello).
	if !client.HomeCapable() {
		g.sendErrorToClient(client, "", "forbidden", "This connection cannot change the home screen")
		return
	}
	if msg.Scope != "" && msg.Scope != surface.HomeScope {
		g.sendErrorToClient(client, "", "invalid_request", "Only home tiles can be dismissed")
		return
	}
	if !surface.ValidID(msg.WidgetID) {
		g.sendErrorToClient(client, "", "invalid_request", "Malformed tile id")
		return
	}
	res, kept, err := g.surface.DismissHome(msg.WidgetID)
	if err != nil {
		// Usually the tile is already gone (closed on another device, or
		// removed by the agent meanwhile): bring this client up to date.
		g.sendHomeSnapshot(client)
		return
	}
	g.logger.Info("home tile dismissed by the user", "client_id", client.ID, "widget", msg.WidgetID,
		"kept_for_next_refresh", kept)
	for _, w := range res.Warnings {
		g.logger.Warn("home tile dismissed", "widget", msg.WidgetID, "warning", w)
	}
}

// handleSurfaceCheck ticks or unticks a checklist item on a home tile for
// the user. No agent turn is involved: the tile is stored with the new
// flag and every client showing the home screen gets it. A tile or item
// that is no longer there is answered with a home snapshot.
func (g *Gateway) handleSurfaceCheck(client *Client, msg *protocol.SurfaceCheck) {
	if g.surface == nil {
		return
	}
	if !client.HomeCapable() {
		g.sendErrorToClient(client, "", "forbidden", "This connection cannot change the home screen")
		return
	}
	if msg.Scope != "" && msg.Scope != surface.HomeScope {
		g.sendErrorToClient(client, "", "invalid_request", "Only checklists on home tiles can be ticked")
		return
	}
	if !surface.ValidID(msg.WidgetID) || !surface.ValidID(msg.ItemID) {
		g.sendErrorToClient(client, "", "invalid_request", "Malformed tile or item id")
		return
	}
	res, changed, err := g.surface.CheckHome(msg.WidgetID, msg.ItemID, msg.Done)
	if err != nil {
		g.sendHomeSnapshot(client)
		return
	}
	if !changed {
		return
	}
	for _, w := range res.Warnings {
		g.logger.Warn("checklist item ticked", "widget", msg.WidgetID, "warning", w)
	}
}

// homeStore keeps the home tiles in surface_home_widgets (migration 15).
// The table is small (the widget limit bounds it), so a save rewrites it
// in one transaction.
type homeStore struct {
	db func() *sql.DB
}

func (s homeStore) LoadHome() ([]*surface.Widget, error) {
	db := s.db()
	if db == nil {
		return nil, errors.New("the gateway database is not open")
	}
	rows, err := db.Query(`SELECT id, title, ord, hidden, refresh_every, refresh_instructions, updated_at, root, span, dismissed
		FROM surface_home_widgets ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*surface.Widget
	for rows.Next() {
		var (
			w            surface.Widget
			hidden       int
			dismissed    int
			every, instr string
			root         string
		)
		if err := rows.Scan(&w.ID, &w.Title, &w.Order, &hidden, &every, &instr, &w.UpdatedAt, &root, &w.Span, &dismissed); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(root), &w.Root); err != nil {
			// One unreadable tile must not take the home screen down.
			continue
		}
		w.Slot = surface.HomeScope
		w.Hidden = hidden != 0
		w.Dismissed = dismissed != 0
		if every != "" {
			w.Refresh = &surface.Refresh{Every: every, Instructions: instr}
		}
		out = append(out, &w)
	}
	return out, rows.Err()
}

func (s homeStore) SaveHome(widgets []*surface.Widget) error {
	db := s.db()
	if db == nil {
		return errors.New("the gateway database is not open")
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM surface_home_widgets`); err != nil {
		return err
	}
	for _, w := range widgets {
		root, err := json.Marshal(w.Root)
		if err != nil {
			return fmt.Errorf("tile %s: %w", w.ID, err)
		}
		hidden := 0
		if w.Hidden {
			hidden = 1
		}
		dismissed := 0
		if w.Dismissed {
			dismissed = 1
		}
		var every, instr string
		if w.Refresh != nil {
			every, instr = w.Refresh.Every, w.Refresh.Instructions
		}
		if _, err := tx.Exec(`INSERT INTO surface_home_widgets
			(id, title, ord, hidden, refresh_every, refresh_instructions, updated_at, root, span, dismissed)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			w.ID, w.Title, w.Order, hidden, every, instr, w.UpdatedAt, string(root), w.Span, dismissed); err != nil {
			return fmt.Errorf("tile %s: %w", w.ID, err)
		}
	}
	return tx.Commit()
}

// homeRefresher keeps one scheduler job per refreshing tile. The job is an
// ordinary in-process cron job whose prompt tells the agent to update the
// tile, so it gets the scheduler's persistence, time zone and failure
// tracking, and shows up in the Cron tool like any other job.
type homeRefresher struct {
	g *Gateway
}

func homeRefreshJobID(widgetID string) string { return homeRefreshJobPrefix + widgetID }

func oneLine(s string) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if r == 0 {
			return -1
		}
		return r
	}, s)), " ")
}

// homeRefreshPrompt is what the scheduled turn is asked to do.
func homeRefreshPrompt(w *surface.Widget) string {
	title := oneLine(w.Title)
	if title == "" {
		title = w.ID
	}
	instructions := ""
	if w.Refresh != nil {
		instructions = strings.ReplaceAll(w.Refresh.Instructions, "\x00", "")
	}
	return fmt.Sprintf(`Scheduled refresh of the home-screen tile %q (%s). Nobody is watching this turn.

What the tile should show:
%s

Do this:
1. Get the current data with your tools.
2. Call Widget with action "list" to see the tile's present design, then Widget with action "put", slot "home", id %q and the updated root. Keep the layout and title as they are unless the note above says otherwise. Do not pass refresh_every or refresh_instructions.
3. If the data cannot be fetched, leave the tile unchanged.

Do not message anyone. Finish with one short line saying what changed or why nothing did.`,
		w.ID, title, instructions, w.ID)
}

func (r homeRefresher) SetRefresh(w *surface.Widget, cron string) error {
	sched := r.g.scheduler
	if sched == nil {
		return errors.New("the scheduler is not running")
	}
	title := oneLine(w.Title)
	if title == "" {
		title = w.ID
	}
	job := &scheduler.Job{
		ID:       homeRefreshJobID(w.ID),
		Name:     "Home tile: " + title,
		Schedule: cron,
		Type:     scheduler.JobTypeGo,
		Command:  homeRefreshPrompt(w),
		Enabled:  true,
		Metadata: map[string]interface{}{"home_tile": w.ID},
	}
	// Leave an identical job alone, so restoring jobs at startup does not
	// reset run counts and failure streaks.
	if existing, err := sched.GetJob(job.ID); err == nil && existing != nil &&
		existing.Command == job.Command && existing.Name == job.Name &&
		(existing.Schedule == cron || existing.Schedule == "0 "+cron) {
		return nil
	}
	return sched.AddJob(job)
}

func (r homeRefresher) ClearRefresh(widgetID string) error {
	sched := r.g.scheduler
	if sched == nil {
		return nil
	}
	id := homeRefreshJobID(widgetID)
	if job, err := sched.GetJob(id); err != nil || job == nil {
		return nil // already gone
	}
	return sched.RemoveJob(id)
}

// handleSurfaceWidget applies one widget op to the home screen for a script
// (`conduit widget put`), without an agent turn. The op is the same one the
// Widget tool builds and goes through the same door (Hub.ApplyHome), so it
// gets the same validation, is saved and delivered the same way, and keeps
// the tile's refresh schedule in step. The home screen is the owner's: only
// a connection that is shown it may change it (HomeCapable, which
// handleClientHello grants to owner connections that declared
// surface.home.v1).
//
// Unlike a dismiss, the caller is told how the op went, because a script has
// nothing else to go on. A refused or invalid op gets an error_response that
// says why. A stored op gets a surface_result carrying the hub's warnings,
// so a script can tell a tile that is on screen but was not saved from one
// that will survive a restart.
func (g *Gateway) handleSurfaceWidget(client *Client, msg *protocol.SurfaceWidget) {
	if g.surface == nil {
		g.sendErrorToClient(client, "", "unavailable", "The surface is not enabled on this gateway")
		return
	}
	// The home screen is the owner's; HomeCapable is only ever true for an
	// owner connection (handleClientHello).
	if !client.HomeCapable() {
		g.sendErrorToClient(client, "", "forbidden", "This connection cannot change the home screen")
		return
	}
	if msg.Scope != "" && msg.Scope != surface.HomeScope {
		g.sendErrorToClient(client, "", "invalid_request", "Only home tiles can be changed this way")
		return
	}
	switch msg.Op.Op {
	case surface.OpWidgetPut, surface.OpWidgetPatch, surface.OpWidgetRemove, surface.OpWidgetClear:
	default:
		g.sendErrorToClient(client, "", "invalid_request", "Only widget ops apply to the home screen")
		return
	}
	if msg.Op.Op == surface.OpWidgetPut && (msg.Widget == nil || !surface.ValidID(msg.Widget.ID)) {
		g.sendErrorToClient(client, "", "invalid_request", "widget.put needs a widget with a valid id")
		return
	}
	// The hub stamps the revision and the stored tile onto the op it is
	// given, so it gets a copy and the received frame stays as it was.
	op := msg.Op
	res, err := g.surface.ApplyHome(&op)
	if err != nil {
		g.sendErrorToClient(client, "", "invalid_scene", err.Error())
		return
	}
	if res == nil {
		return
	}
	result := &protocol.SurfaceResult{
		BaseMessage: protocol.BaseMessage{
			Type:      protocol.TypeSurfaceResult,
			ID:        msg.ID, // the request's id, so the caller can match them
			Timestamp: time.Now(),
		},
		Rev:       res.Rev,
		Delivered: res.Delivered,
		Warnings:  res.Warnings,
	}
	g.sendToClient(client, result)
}

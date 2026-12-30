package gateway

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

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
	}, warn: g.logger.Warn})
	hub.SetHomeDeliverer(g.deliverHomeOp)
	g.initItemActions(func() *sql.DB {
		if g.sessions == nil {
			return nil
		}
		return g.sessions.DB()
	})
	// Which chains a list action may name (list_actions_chains.go). Set
	// on the hub in hand: g.surface is not assigned until initSurface
	// returns.
	hub.SetTapChains(tapChainGate{g})
	hub.SetItemActionResolver(itemResolver{g})
	g.warnTapChainsKey()
	hub.SetRefreshScheduler(homeRefresher{g: g})
	hub.SetHomeLoadWarner(func(ids []string) {
		g.logger.Warn("saved home tiles were left out: their scene no longer validates, or they have no scene and are not a built-in tile",
			"tiles", ids)
	})
	g.initMemberHome(hub)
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

// HomePagesCapable reports whether the client is shown the home screen as
// pages (it declared surface.home.pages.v1 beside surface.home.v1).
func (c *Client) HomePagesCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return (c.home || c.memberHome) && c.homePages
}

func (c *Client) setHomePagesCapable(v bool) {
	c.mu.Lock()
	c.homePages = v
	c.mu.Unlock()
}

func homeOpMessage(op *surface.Op) interface{} {
	msg := surfaceOpMessage("", op)
	msg.Scope = surface.HomeScope
	return msg
}

// deliverHomeOp sends a home op to every client that is shown the home
// screen, whatever session it is on: the paged form to clients that know
// pages, the form they always got to the others (surface/home_forms.go).
func (g *Gateway) deliverHomeOp(ch surface.HomeChange) int {
	// The row action queue follows the tiles (list_actions_worker.go),
	// whether or not a client is there to be told.
	g.noteHomeOpForItems(ch.Paged)
	if g.ws == nil {
		return 0
	}
	rowState := ch.Paged != nil && ch.Paged.Op == surface.OpItemState
	if !rowState {
		// A tile put, hidden, dismissed or removed may change which entities
		// home clients are shown. Called under the hub's home lock: this only
		// marks clients for the pusher's next tick.
		g.noteEntityHomeChanged()
	}
	// An op on a sheet goes to the connections that hold it open and to
	// nobody else (plugin_sheets.go). The others miss one revision, as
	// for a row's state.
	holders, isSheet := g.sheetHolders(homeOpWidget(ch.Paged))
	g.ws.ClientMu.RLock()
	targets := make([]*Client, 0, 2)
	for _, c := range g.ws.Clients {
		if isSheet && !holders[c.ID] {
			continue
		}
		// A row's state goes to the clients that draw rows with it. The
		// others miss one revision and ask for the home screen at the next
		// op they are sent, as for any gap.
		if c.HomeCapable() && (!rowState || c.ListCapable()) {
			targets = append(targets, c)
		}
	}
	g.ws.ClientMu.RUnlock()
	if len(targets) == 0 {
		return 0
	}
	// A few forms of one op: with or without pages, with or without the
	// rows' overlay, as stored or as a client that does not know the
	// journal additions draws it. Each is built once.
	// The same for the health nodes (surface.LegacyHealthOp) and the media
	// nodes (surface.LegacyMediaOp).
	type form struct{ paged, list, journal, flap, health, media, rich, layout, compact, bars, forms, wall, timeline, house bool }
	built := map[form]interface{}{}
	for _, c := range targets {
		f := form{paged: c.HomePagesCapable(), list: c.ListCapable(), journal: c.JournalCapable(), flap: c.FlapCapable(), health: c.HealthCapable(), media: c.MediaNodesCapable(), rich: c.RichCapable(), layout: c.LayoutCapable(), compact: c.CompactCapable(), bars: c.BarsCapable(), forms: c.FormsCapable(), wall: c.CameraWallCapable(), timeline: c.CameraEventsDeclared(), house: c.HouseCapable()}
		msg, ok := built[f]
		if !ok {
			op := ch.Legacy
			if f.paged {
				op = ch.Paged
			}
			if f.list {
				op = g.withItemStates(op)
			}
			if !f.journal {
				op = surface.LegacyListOp(op)
			}
			msg = homeOpMessage(flapOp(c, healthOp(c, mediaOp(c, richOp(c, layoutOp(c, compactOp(c, barsOp(c, formsOp(c, g.wallOp(c, op))))))))))
			built[f] = msg
		}
		g.sendToClient(c, msg)
	}
	return len(targets)
}

// homeOpWidget is the id of the one widget a home op is about, "" for a
// snapshot or an op about none.
func homeOpWidget(op *surface.Op) string {
	if op == nil {
		return ""
	}
	if op.Op == surface.OpWidgetPut && op.Widget != nil {
		return op.Widget.ID
	}
	return op.WidgetID
}

func (g *Gateway) sendHomeSnapshot(client *Client) {
	if g.surface == nil || !client.HomeCapable() {
		return
	}
	snap, err := g.surface.HomeSnapshotFor(client.HomePagesCapable())
	if err != nil {
		g.logger.Warn("home screen unavailable", "error", err)
	}
	snap = g.withHeldSheets(client, snap)
	if client.ListCapable() {
		snap = g.withItemStates(snap)
	}
	if !client.JournalCapable() {
		snap = surface.LegacyListOp(snap)
	}
	g.sendToClient(client, homeOpMessage(flapOp(client, healthOp(client, mediaOp(client, richOp(client, layoutOp(client, compactOp(client, barsOp(client, formsOp(client, g.wallOp(client, snap)))))))))))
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
	if client.MemberHomeCapable() && (msg.Scope == "" || msg.Scope == surface.HomeScope) && surface.ValidID(msg.WidgetID) {
		g.handleMemberDismiss(client, msg)
		return
	}
	// The owner's home screen; HomeCapable is only ever true for an owner
	// connection (handleClientHello).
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
	if client.MemberHomeCapable() && (msg.Scope == "" || msg.Scope == surface.HomeScope) &&
		surface.ValidID(msg.WidgetID) && surface.ValidID(msg.ItemID) {
		g.handleMemberCheck(client, msg)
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

// handleSurfacePlace moves a home tile to another page because the user
// did so in the client. No agent turn is involved: the tile goes to the end
// of the target page (or, from a layout client that sends order_ids, where
// it was dropped), the change is saved as the user's own placement, which
// rules and later puts do not undo, and every client showing the home
// screen gets it. A built-in tile with no home widget gets a
// placement-only entry. An unknown tile or page, or a tile already on that
// page, is answered with a home snapshot, which shows the client where the
// gateway has the tile.
func (g *Gateway) handleSurfacePlace(client *Client, msg *protocol.SurfacePlace) {
	if g.surface == nil {
		return
	}
	if client.MemberHomeCapable() {
		g.handleMemberPlace(client, msg)
		return
	}
	if !client.HomeCapable() {
		g.sendErrorToClient(client, "", "forbidden", "This connection cannot change the home screen")
		return
	}
	if msg.Scope != "" && msg.Scope != surface.HomeScope {
		g.sendErrorToClient(client, "", "invalid_request", "Only home tiles can be moved between pages")
		return
	}
	if !surface.ValidID(msg.WidgetID) || !surface.ValidPageID(msg.Page) {
		g.sendErrorToClient(client, "", "invalid_request", "Malformed tile or page id")
		return
	}
	var (
		res *surface.Result
		err error
	)
	if client.LayoutCapable() && (len(msg.OrderIDs) > 0 || msg.Column != 0) {
		// Where on the page it landed, from a layout client
		// (rich_client_layout.go).
		if len(msg.OrderIDs) > surface.MaxReorderIDs || msg.Column < 0 || msg.Column > surface.MaxHomeSpan {
			g.sendErrorToClient(client, "", "invalid_request", "order_ids names at most 64 tiles and column is 1 to 4")
			return
		}
		res, err = g.surface.ReorderHome(msg.WidgetID, msg.Page, msg.OrderIDs, msg.Column)
	} else {
		res, err = g.surface.PlaceHome(surface.Placement{ID: msg.WidgetID, Page: msg.Page, ByUser: true})
	}
	if err != nil || res.Unchanged {
		// Every surface_place is answered: the client rolls its move back
		// when neither a put for the tile nor a snapshot arrives. A tile
		// already on that page changes nothing, so the snapshot confirms
		// where the gateway has it.
		g.sendHomeSnapshot(client)
		return
	}
	g.logger.Info("home tile moved by the user", "client_id", client.ID, "widget", msg.WidgetID, "page", msg.Page)
	for _, w := range res.Warnings {
		g.logger.Warn("home tile moved", "widget", msg.WidgetID, "warning", w)
	}
}

// homeStore keeps the owner's home tiles in surface_home_widgets
// (migration 15; page 19, fields 20, principal and shared 21, detail 28,
// col 29, size 30, overrides 32: only rows whose principal is 'owner';
// rules in rich_client_home_rules.go).
// The table is small (the widget limit bounds it), so a save rewrites it
// in one transaction.
type homeStore struct {
	db func() *sql.DB
	// warn is told about a saved value that could not be read and was
	// left out (nil: nobody is told). The tile itself is kept.
	warn func(msg string, args ...any)
}

// warnf reports a saved value that was left out.
func (s homeStore) warnf(msg string, args ...any) {
	if s.warn != nil {
		s.warn(msg, args...)
	}
}

func (s homeStore) LoadHome() ([]*surface.Widget, error) {
	db := s.db()
	if db == nil {
		return nil, errors.New("the gateway database is not open")
	}
	rows, err := db.Query(`SELECT id, title, ord, hidden, refresh_every, refresh_instructions, updated_at, root, span, dismissed, page, fields, shared, detail, col, size, overrides
		FROM surface_home_widgets WHERE principal = 'owner' ORDER BY id`)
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
			shared       int
			every, instr string
			root         string
			page         sql.NullString
			fields       sql.NullString
			size         string
			overrides    string
		)
		if err := rows.Scan(&w.ID, &w.Title, &w.Order, &hidden, &every, &instr, &w.UpdatedAt, &root, &w.Span, &dismissed, &page, &fields, &shared, &w.Detail, &w.Column, &size, &overrides); err != nil {
			return nil, err
		}
		// A size that cannot be read leaves the tile without limits; the
		// tile itself is still shown (migration 30).
		if ts, err := surface.DecodeTileSize(size); err != nil {
			s.warnf("a home tile's saved size could not be read and was left out", "tile", w.ID, "error", err)
		} else {
			w.Size = ts
		}
		// Overrides that cannot be read are forgotten: the tile stays
		// where it is, as its own place (migration 32).
		if o, err := surface.DecodeOverrides(overrides); err != nil {
			s.warnf("a home tile's saved overrides could not be read and were left out", "tile", w.ID, "error", err)
		} else {
			w.Overrides = o
		}
		w.Page = page.String
		w.Fields = decodeFields(fields)
		// A placement-only entry (a built-in tile moved to a page) is
		// stored with the scene "null" and comes back with no scene.
		if err := json.Unmarshal([]byte(root), &w.Root); err != nil {
			// One unreadable tile must not take the home screen down.
			continue
		}
		w.Slot = surface.HomeScope
		w.Hidden = hidden != 0
		w.Dismissed = dismissed != 0
		w.Shared = shared != 0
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
	if err := saveHomeTiles(tx, widgets); err != nil {
		return err
	}
	return tx.Commit()
}

// saveHomeTiles rewrites the owner's rows of surface_home_widgets inside
// tx; members' rows (principal m_*) are never touched here. A tile on the
// first page with no page recorded keeps a NULL page.
func saveHomeTiles(tx *sql.Tx, widgets []*surface.Widget) error {
	if _, err := tx.Exec(`DELETE FROM surface_home_widgets WHERE principal = 'owner'`); err != nil {
		return err
	}
	for _, w := range widgets {
		if surface.IsPluginSheet(w.ID) {
			continue // a sheet lives only while a client holds it open
		}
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
		shared := 0
		if w.Shared {
			shared = 1
		}
		var every, instr string
		if w.Refresh != nil {
			every, instr = w.Refresh.Every, w.Refresh.Instructions
		}
		var page interface{}
		if w.Page != "" {
			page = w.Page
		}
		fields, err := encodeFields(w.Fields)
		if err != nil {
			return fmt.Errorf("tile %s: %w", w.ID, err)
		}
		if _, err := tx.Exec(`INSERT INTO surface_home_widgets
			(id, title, ord, hidden, refresh_every, refresh_instructions, updated_at, root, span, dismissed, page, fields, principal, shared, detail, col, size, overrides)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'owner', ?, ?, ?, ?, ?)`,
			w.ID, w.Title, w.Order, hidden, every, instr, w.UpdatedAt, string(root), w.Span, dismissed, page, fields, shared, w.Detail, w.Column, surface.EncodeTileSize(w.Size), surface.EncodeOverrides(w.Overrides)); err != nil {
			return fmt.Errorf("tile %s: %w", w.ID, err)
		}
	}
	return nil
}

// LoadHomePages returns the saved page list, or nil when none was ever
// saved (the home screen then has one page).
func (s homeStore) LoadHomePages() ([]surface.Page, error) {
	db := s.db()
	if db == nil {
		return nil, errors.New("the gateway database is not open")
	}
	rows, err := db.Query(`SELECT id, name, layout FROM surface_home_pages ORDER BY pos, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []surface.Page
	for rows.Next() {
		var (
			p      surface.Page
			layout string
		)
		if err := rows.Scan(&p.ID, &p.Name, &layout); err != nil {
			return nil, err
		}
		// A layout that cannot be used leaves the page a grid (migration 31).
		if l, err := surface.DecodePageLayout(layout); err != nil {
			s.warnf("a home page's saved layout could not be used and was left out", "page", p.ID, "error", err)
		} else {
			p.Base = l
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SaveHomePages writes the page list and every tile in one transaction,
// since a page change can move tiles.
func (s homeStore) SaveHomePages(pages []surface.Page, widgets []*surface.Widget) error {
	db := s.db()
	if db == nil {
		return errors.New("the gateway database is not open")
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM surface_home_pages`); err != nil {
		return err
	}
	for i, p := range pages {
		if _, err := tx.Exec(`INSERT INTO surface_home_pages (id, name, pos, layout) VALUES (?, ?, ?, ?)`, p.ID, p.Name, i, surface.EncodePageLayout(p.Base)); err != nil {
			return fmt.Errorf("page %s: %w", p.ID, err)
		}
	}
	if err := saveHomeTiles(tx, widgets); err != nil {
		return err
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
	if len(w.Fields) > 0 {
		return homeRefreshFieldsPrompt(w, title, instructions)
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
	// A job that is there keeps its history, and what the owner chose for
	// it: its model, and that it is paused.
	if up, ok := sched.(jobEditor); ok {
		_, err := up.UpdateJob(job.ID, "", scheduler.JobChange{Name: &job.Name, Schedule: &job.Schedule, Command: &job.Command})
		if !errors.Is(err, scheduler.ErrNoJob) {
			return err
		}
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

// homeRefreshFieldsPrompt is the refresh prompt of a tile with fields: it
// names them and asks for new values only, which costs far less than
// reading and restating the whole tile.
func homeRefreshFieldsPrompt(w *surface.Widget, title, instructions string) string {
	return fmt.Sprintf(`Scheduled refresh of the home-screen tile %q (%s). Nobody is watching this turn.

What the tile should show:
%s

Its fields (the nodes that carry data): %s.

Do this:
1. Get the current data with your tools.
2. Call Widget with action "patch", slot "home", id %q and data holding new values for the fields only, e.g. {"<field id>": {"value": "..."}}. The layout stays as it is: do not call put, and do not pass refresh_every or refresh_instructions.
3. If the data cannot be fetched, leave the tile unchanged.

Do not message anyone. Finish with one short line saying what changed or why nothing did.`,
		w.ID, title, instructions, surface.FieldList(w.Fields), w.ID)
}

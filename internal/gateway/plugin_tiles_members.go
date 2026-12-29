package gateway

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"conduit/internal/plugins"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// Plugin tiles on members' home screens (docs/plugins.md, "Members'
// tiles"): the entry's `tiles`, for each member who has the plugin of
// their own and a home screen, drawn from that member's instance.
//
// A member has a pluginTileSet of their own, and everything that draws,
// taps or opens a tile is handed the set of the person whose home the
// connection shows (tilesOf). There is no look-up by tile id alone: the
// owner's tile and a member's have the same id, and a set only ever leads
// to its own person's tiles (surface/home_member_plugins.go) and instance
// (memberPlugins.enterOwn). In the row action queue, which holds
// everybody's, a member's tile goes by surface.MemberTileKey.
//
// Tiles are drawn while the member has a connection that shows the home
// screen, each member's by a loop of their own, so that nobody waits for
// another person's plugin.

const (
	// memberTileOrder is where a member's plugin tiles sort: after tiles
	// placed low by hand, before those with no place.
	memberTileOrder = 500
	// memberTileSendEvery is how often a home is sent while its tiles are
	// being drawn one after another.
	memberTileSendEvery = 300 * time.Millisecond
	// memberTileRetry is how soon a tile is drawn again when the member's
	// plugin processes were all in use.
	memberTileRetry = 2 * time.Second
)

// memberTileSets are the members' sets by principal id. A set, once made,
// is never replaced: a draw in flight finds what its tile became there.
type memberTileSets struct {
	mu     sync.Mutex
	sets   map[string]*pluginTileSet
	closed bool
	loops  sync.WaitGroup
}

// pluginSaid is a failure in the plugin's own words, meant for the person
// whose tile it is.
type pluginSaid string

func (e pluginSaid) Error() string { return string(e) }

// tileKey is a tile's name among everybody's: its id for the owner's.
func tileKey(who, id string) string {
	if who == "" {
		return id
	}
	return surface.MemberTileKey(who, id)
}

func (ts *pluginTileSet) key(id string) string { return tileKey(ts.who, id) }

func pluginTierFor(who string) string {
	if who == "" {
		return itemTierPlugin
	}
	return itemTierMemberPlugin
}

func (ts *pluginTileSet) pluginTier() string { return pluginTierFor(ts.who) }

// tileLogReason is err for the log: a member's plugin may quote their
// records, so of its words only that there were some.
func tileLogReason(who string, err error) string {
	if who == "" {
		return err.Error()
	}
	var said pluginSaid
	if errors.As(err, &said) {
		return "the plugin reported an error"
	}
	return plugins.LogReason(err)
}

func (ts *pluginTileSet) logReason(err error) string { return tileLogReason(ts.who, err) }

// itemLogError is a failed entry's error for the log.
func itemLogError(e itemEntry, err error) string {
	if e.Tier == itemTierMemberPlugin && strings.Contains(err.Error(), itemPluginReasonMark) {
		return "the plugin reported an error"
	}
	return err.Error()
}

// holds reports whether client may act on tile id: a sheet is only for the
// connections that hold it open.
func (ts *pluginTileSet) holds(client *Client, id string) bool {
	if !surface.IsPluginSheet(id) {
		return true
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	s := ts.sheets[id]
	return s != nil && s.holders[client.ID]
}

// tileSet is person who's set ("" for the owner's), nil for a member who
// has none.
func (g *Gateway) tileSet(who string) *pluginTileSet {
	if who == "" {
		return &g.pluginTiles
	}
	g.memberTiles.mu.Lock()
	defer g.memberTiles.mu.Unlock()
	return g.memberTiles.sets[who]
}

// memberTileSet is member who's set, made when there is none.
func (g *Gateway) memberTileSet(who string) *pluginTileSet {
	mt := &g.memberTiles
	mt.mu.Lock()
	defer mt.mu.Unlock()
	ts := mt.sets[who]
	if ts == nil {
		ts = &pluginTileSet{who: who, sheets: map[string]*openSheet{}, closing: map[string]string{},
			dirty: map[string]bool{}, state: map[string]pluginTileState{}, wake: make(chan struct{}, 1), every: pluginTileEvery}
		if mt.sets == nil {
			mt.sets = map[string]*pluginTileSet{}
		}
		mt.sets[who] = ts
	}
	return ts
}

// tilesOf is the set of the person whose home screen client shows and may
// act on now: the owner's, or the member's own. Nil for any other
// connection.
func (g *Gateway) tilesOf(client *Client) *pluginTileSet {
	if client.Owner {
		if client.HomeCapable() {
			return &g.pluginTiles
		}
		return nil
	}
	p := client.TurnPrincipal()
	if !client.MemberHomeCapable() || !g.memberHomeOn(p) {
		return nil
	}
	return g.memberTileSet(p.ID)
}

// clientTileSet is tilesOf without asking whether they still may: for what
// the connection held.
func (g *Gateway) clientTileSet(client *Client) *pluginTileSet {
	if client.Owner {
		return &g.pluginTiles
	}
	if p := client.TurnPrincipal(); p.IsMember() {
		return g.tileSet(p.ID)
	}
	return nil
}

// tileWidget is tile id on the set's person's home.
func (g *Gateway) tileWidget(ts *pluginTileSet, id string) (*surface.Widget, bool) {
	if ts.who == "" {
		return g.surface.HomeWidget(id)
	}
	return g.surface.MemberPluginWidget(ts.who, id)
}

// listAction is what a row on person who's home offers.
func (g *Gateway) listAction(who, widgetID, nodeID, itemID, action string, shown map[string]bool) (surface.ListActionDecl, string) {
	if who == "" {
		return g.surface.HomeListAction(widgetID, nodeID, itemID, action, shown)
	}
	return g.surface.MemberListAction(who, widgetID, nodeID, itemID, action, shown)
}

// tilePlugin is the plugin behind the set's tiles: the owner's, or, for a
// member who has it now, theirs as far as its entry and manifest go (it is
// not called; callFromTap finds the instance).
func (g *Gateway) tilePlugin(ts *pluginTileSet, name string) *plugins.Plugin {
	if ts == nil || ts.who == "" {
		return plugins.Find(g.pluginList(), name)
	}
	return g.memberPlugins.device(ts.who, name)
}

// callFromTap runs tool for a tap by person who ("" for the owner): on p,
// or on the member's own instance of it.
func (g *Gateway) callFromTap(ctx context.Context, who string, p *plugins.Plugin, tool string, args map[string]interface{}) (*plugins.CallResult, error) {
	cctx, cancel := context.WithTimeout(itemRunContextFor(ctx, who), time.Duration(p.Entry.Timeout())*time.Second+5*time.Second)
	defer cancel()
	cc := plugins.CallContext{Origin: plugins.OriginTap, RootOrigin: plugins.OriginTap, Principal: "owner"}
	if who == "" {
		return p.Call(cctx, tool, args, cc)
	}
	cc.Principal = who
	own, rctx, release, err := g.memberPlugins.enterOwn(cctx, who, p.Name())
	if err != nil {
		return nil, err
	}
	defer release()
	res, err := own.Call(rctx, tool, args, cc)
	if err != nil {
		return nil, err
	}
	res.Error = own.HidePaths(res.Error)
	return res, nil
}

// memberTilesFor lists the tiles member who has now and the plugins of
// their own that are loaded. Nothing is started.
func (g *Gateway) memberTilesFor(who string) (tiles []pluginTile, have map[string]bool) {
	have = map[string]bool{}
	if g.surface == nil || g.memberPlugins == nil {
		return nil, have
	}
	a, err := g.memberPlugins.allowed(who, g.pluginList())
	if err != nil {
		return nil, have
	}
	for _, p := range a.own {
		if !p.Loaded() {
			continue
		}
		have[p.Name()] = true
		views := p.Entry.Tiles
		if len(p.Entry.MemberTiles) > 0 {
			views = p.Entry.MemberTiles
		}
		for _, v := range views {
			tiles = append(tiles, pluginTile{id: surface.PluginTileID(p.Name(), v), plugin: p.Name(), view: v, p: p,
				order: memberTileOrder + len(tiles)})
		}
	}
	return tiles, have
}

// syncMemberTiles brings members' tiles in line with who is connected and
// what each has now. The member watcher calls it every second; it looks at
// nothing while no member was connected.
func (g *Gateway) syncMemberTiles() {
	if g.ws == nil || g.surface == nil {
		return
	}
	live := map[string]bool{}
	g.ws.ClientMu.RLock()
	for _, c := range g.ws.Clients {
		if c.MemberHomeCapable() && !c.Gone() {
			live[c.TurnPrincipal().ID] = true
		}
	}
	g.ws.ClientMu.RUnlock()
	g.memberTiles.mu.Lock()
	for id := range g.memberTiles.sets {
		live[id] = live[id] || false
	}
	g.memberTiles.mu.Unlock()
	for id, on := range live {
		g.syncMemberTilesOf(id, on)
	}
}

// syncMemberTilesOf is syncMemberTiles for one member; live says whether a
// connection shows their home.
func (g *Gateway) syncMemberTilesOf(who string, live bool) {
	p, err := principal.Member(who)
	if err != nil {
		return
	}
	var tiles []pluginTile
	have := map[string]bool{}
	if g.memberHomeOn(p) {
		tiles, have = g.memberTilesFor(who)
	} else {
		live = false
	}
	if len(tiles) == 0 && g.tileSet(who) == nil {
		return
	}
	ts := g.memberTileSet(who)
	changes := g.memberPlugins.changeCount()
	want := map[string]bool{}
	for _, t := range tiles {
		want[t.id] = true
	}
	ts.mu.Lock()
	var gone []string
	old := map[string]bool{}
	for _, t := range ts.tiles {
		old[t.id] = true
		if !want[t.id] {
			gone = append(gone, t.id)
		}
	}
	for id, s := range ts.sheets {
		if !have[s.tile.plugin] {
			gone = append(gone, id)
			delete(ts.sheets, id)
		}
	}
	for _, id := range gone {
		delete(ts.dirty, id)
		delete(ts.state, id)
	}
	ts.tiles = tiles
	mark := false
	for _, t := range tiles {
		// New, or perhaps drawn by a plugin replaced since.
		if !old[t.id] || ts.seen != changes {
			ts.dirty[t.id], mark = true, true
		}
	}
	ts.seen = changes
	start := live && len(tiles) > 0 && ts.cancel == nil
	if !live && ts.cancel != nil {
		ts.cancel()
		ts.cancel = nil
	}
	ts.mu.Unlock()

	for _, id := range gone {
		g.dropMemberTile(ts, id)
	}
	if len(gone) > 0 {
		g.deliverMemberHome(who)
	}
	switch {
	case start:
		g.startMemberTiles(ts)
	case mark:
		ts.nudge()
	}
}

func (ts *pluginTileSet) nudge() {
	select {
	case ts.wake <- struct{}{}:
	default:
	}
}

// startMemberTiles starts the loop that keeps one member's tiles current.
func (g *Gateway) startMemberTiles(ts *pluginTileSet) {
	mt := &g.memberTiles
	mt.mu.Lock()
	defer mt.mu.Unlock()
	if mt.closed {
		return
	}
	ctx, cancel := context.WithCancel(g.lifecycleCtx())
	ts.mu.Lock()
	if ts.cancel != nil {
		ts.mu.Unlock()
		cancel()
		return
	}
	ts.cancel = cancel
	ts.mu.Unlock()
	mt.loops.Add(1)
	go func() {
		defer mt.loops.Done()
		g.runSafe("member_plugin_tiles", nil, func() { g.memberTileLoop(ctx, ts) })
	}()
}

func (g *Gateway) memberTileLoop(ctx context.Context, ts *pluginTileSet) {
	ts.markAll()
	tick := time.NewTicker(ts.every)
	defer tick.Stop()
	for {
		g.drawDirtyTiles(ctx, ts, func(pluginTile) bool { return true })
		select {
		case <-ctx.Done():
			return
		case <-ts.wake:
		case <-tick.C:
			ts.markAll()
		}
	}
}

// stopMemberTiles stops every member's loop and waits for the draws in
// flight, up to ctx.
func (g *Gateway) stopMemberTiles(ctx context.Context) {
	mt := &g.memberTiles
	mt.mu.Lock()
	mt.closed = true
	for _, ts := range mt.sets {
		ts.mu.Lock()
		if ts.cancel != nil {
			ts.cancel()
			ts.cancel = nil
		}
		ts.mu.Unlock()
	}
	mt.mu.Unlock()
	done := make(chan struct{})
	go func() { mt.loops.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		g.logger.Warn("members' plugin tiles did not stop in time", "component", "plugins")
	}
}

// memberViewsChanged is told of the views a call on member who's own
// plugin changed.
func (g *Gateway) memberViewsChanged(who, plugin string, views []string) {
	if ts := g.tileSet(who); ts != nil {
		ts.viewsChanged(plugin, views)
	}
}

// wants reports whether the set still has tile id.
func (ts *pluginTileSet) wants(id string) bool {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.sheets[id] != nil || slices.ContainsFunc(ts.tiles, func(t pluginTile) bool { return t.id == id })
}

// memberTileChanged follows a tile just stored: its rows' waiting states,
// and the home to be sent. A tile the member lost while it was drawn goes
// again: syncMemberTilesOf takes it off the set before it removes it.
func (g *Gateway) memberTileChanged(ts *pluginTileSet, w *surface.Widget) {
	if !ts.wants(w.ID) {
		g.dropMemberTile(ts, w.ID)
		return
	}
	g.noteTileOpForItems(ts.who, &surface.Op{Op: surface.OpWidgetPut, Widget: w})
	ts.unsent.Store(true)
}

// dropMemberTile takes a tile or sheet off the member's home, with what
// waited on its rows.
func (g *Gateway) dropMemberTile(ts *pluginTileSet, id string) {
	g.surface.RemoveMemberPluginTile(ts.who, id)
	g.noteTileOpForItems(ts.who, &surface.Op{Op: surface.OpWidgetRemove, WidgetID: id})
}

// sendDrawnTiles sends a member their home when a draw changed it. While
// more is to be drawn it is sent every memberTileSendEvery. The owner's
// tiles were sent as they were put.
func (g *Gateway) sendDrawnTiles(ts *pluginTileSet, more bool) {
	if ts.who == "" || !ts.unsent.Load() {
		return
	}
	now := time.Now().UnixNano()
	if more && now-ts.sentAt.Load() < int64(memberTileSendEvery) {
		return
	}
	ts.sentAt.Store(now)
	ts.unsent.Store(false)
	g.deliverMemberHome(ts.who)
}

// memberTileNotDrawn shows a member why their tile is not there, in words
// that say nothing about the server: the plugin's own, or a general line.
func (g *Gateway) memberTileNotDrawn(ts *pluginTileSet, t pluginTile, why error) error {
	switch {
	case errors.Is(why, errMemberPluginGone):
		return why
	case errors.Is(why, errMemberPluginBusy):
		time.AfterFunc(memberTileRetry, func() {
			if ts.wants(t.id) {
				ts.mu.Lock()
				ts.dirty[t.id] = true
				ts.mu.Unlock()
				ts.nudge()
			}
		})
		if _, ok := g.tileWidget(ts, t.id); ok {
			return why
		}
	}
	text := "This could not be shown just now."
	var said pluginSaid
	if errors.As(why, &said) {
		text = clipRunes(t.p.HidePaths(string(said)), 1000)
	}
	note := surface.Node{"type": "text", "id": surface.PluginNoteID, "style": "caption", "value": text}
	if err := g.putPluginTile(ts, t, viewTitle(t.p, t.view), pluginHead{}, note, 0); err != nil {
		g.logger.Warn("member's plugin tile could not be drawn", "component", "plugins", "tile", ts.key(t.id), "error", err)
	}
	return why
}

// viewTitle is the title the manifest gives a view, else its name.
func viewTitle(p *plugins.Plugin, view string) string {
	if p != nil && p.Manifest != nil {
		for _, v := range p.Manifest.Views {
			if v.Name == view && v.Title != "" {
				return v.Title
			}
		}
	}
	return view
}

// memberTileSupports is what gateway_info says a member's connection may
// use of its home tiles: rows and buttons, sheets, refresh.
func (g *Gateway) memberTileSupports(client *Client) []string {
	p := client.TurnPrincipal()
	if g.surface == nil || g.itemActions.q == nil || !g.memberHomeOn(p) {
		return nil
	}
	if tiles, _ := g.memberTilesFor(p.ID); len(tiles) == 0 {
		return nil
	}
	return []string{protocol.CapabilitySurfaceListV1, protocol.CapabilitySurfaceListV2,
		protocol.CapabilitySurfaceSheetV1, protocol.CapabilitySurfaceRefreshV1}
}

// memberListForm is a member's home as client draws its lists: the sheets
// it holds open, the waiting states of rows, the journal additions.
func (g *Gateway) memberListForm(client *Client, op *surface.Op) *surface.Op {
	op = g.withHeldSheets(client, op)
	if client.ListCapable() {
		op = g.withItemStatesOf(client.TurnPrincipal().ID, op)
	}
	if !client.JournalCapable() {
		op = surface.LegacyListOp(op)
	}
	return op
}

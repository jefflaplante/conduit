package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"conduit/internal/plugins"
	"conduit/internal/surface"
)

// Plugin tiles (docs/plugins.md): the views an entry lists in `tiles` are
// home tiles the gateway draws itself, by running `view <name>`, with id
// plugin.<plugin>.<view>. A tile is drawn at start, again when a call
// (the agent's, a swipe's) reports its view changed, and every
// pluginTileEvery so changes made outside the gateway (the plugin's own
// CLI) and the passing of the day show up. A draw whose scene is the one
// already stored writes nothing, so a tile the user closed stays closed
// until its content changes. The plugin's text reaches the owner's home
// screen, and the household's for the views the entry lists in
// `household_views` (surface/shared_plugin.go): the Widget tool lists such a tile without its scene.

const (
	// pluginTileEvery is how often every plugin tile is drawn again.
	pluginTileEvery = 5 * time.Minute
	// pluginTileDrawTimeout bounds one draw beyond the plugin's timeout.
	pluginTileDrawTimeout = 10 * time.Second
	// pluginTileSlow is how long a draw may take before the log names it.
	pluginTileSlow = 5 * time.Second
)

// pluginTile is one configured tile.
type pluginTile struct {
	id, plugin, view string
	p                *plugins.Plugin
	// page is the id of the home page the entry asks for ("" for none)
	// and order the tile's place on it, from 1 (plugin_tiles_page.go).
	page  string
	order int
	// A sheet (plugin_sheets.go): the view drawn with args, kept only
	// while a connection holds it open.
	args  map[string]interface{}
	sheet bool
}

// pluginTileState is how a tile's last draw went.
type pluginTileState struct {
	err string // "" when the plugin's view is shown
	at  time.Time
}

// pluginTileSet keeps the configured tiles and their redraw loop.
type pluginTileSet struct {
	mu sync.Mutex
	// drawing holds the lock of each tile being drawn or waited for, by
	// tile id: one draw of a tile at a time, while different tiles never
	// wait for each other (lockDraw).
	drawing map[string]*tileDrawLock
	tiles   []pluginTile
	sheets  map[string]*openSheet // open sheets by widget id (plugin_sheets.go)
	// closing names, while a sheet is being removed, the connection that
	// closed it last.
	closing map[string]string
	dirty   map[string]bool
	state   map[string]pluginTileState
	wake    chan struct{}
	cancel  context.CancelFunc
	done    chan struct{}
	every   time.Duration
	// images remembers the stored image of each picture address a view
	// named (plugin_tiles_images.go).
	images pluginImageCache
}

// initPluginTiles reads the configured tiles of the loaded plugins and
// has each plugin report the views its calls change.
func (g *Gateway) initPluginTiles() {
	defer g.shareOwnerPluginTiles() // with ts.mu released
	ts := &g.pluginTiles
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.tiles = nil
	ts.sheets = map[string]*openSheet{}
	ts.closing = map[string]string{}
	ts.dirty = map[string]bool{}
	ts.state = map[string]pluginTileState{}
	ts.wake = make(chan struct{}, 1)
	if ts.every == 0 {
		ts.every = pluginTileEvery
	}
	ts.tiles = g.configuredPluginTiles()
}

// ownerHouseholdTiles lists the ids of the owner's tiles their config
// shares with the household (household_views of the enabled entries).
func (g *Gateway) ownerHouseholdTiles() []string {
	var ids []string
	for _, p := range g.pluginList() {
		if p.Entry.Disabled {
			continue
		}
		for _, v := range p.Entry.HouseholdViews {
			ids = append(ids, surface.PluginTileID(p.Name(), v))
		}
	}
	return ids
}

// shareOwnerPluginTiles puts ownerHouseholdTiles in use. Members lose a
// tile no longer listed at once, before anything is drawn again. It takes
// the hub's home lock, under which the delivery of a home op takes ts.mu:
// call it without ts.mu.
func (g *Gateway) shareOwnerPluginTiles() {
	if g.surface != nil {
		g.surface.SetOwnerHouseholdTiles(g.ownerHouseholdTiles())
	}
}

// configuredPluginTiles lists the tiles of the enabled plugins and has
// each plugin report the views its calls change.
func (g *Gateway) configuredPluginTiles() []pluginTile {
	var out []pluginTile
	for _, p := range g.pluginList() {
		if p.Entry.Disabled {
			continue
		}
		for _, v := range p.Entry.Tiles {
			out = append(out, pluginTile{id: surface.PluginTileID(p.Name(), v), plugin: p.Name(), view: v, p: p})
		}
		p.OnChanged(g.pluginViewsChanged)
	}
	return out
}

// rebuildPluginTiles reads the tile list again after a plugin reload
// (plugin_reload.go), keeping open sheets: each is drawn from then on by
// the new plugin of its name, or by the one it had when its plugin is
// gone, until it is closed. The loop is stopped; starting it again
// removes, places and draws.
func (g *Gateway) rebuildPluginTiles() {
	ts := &g.pluginTiles
	ts.mu.Lock()
	if ts.wake == nil {
		ts.mu.Unlock()
		g.initPluginTiles()
		return
	}
	defer g.shareOwnerPluginTiles() // with ts.mu released
	defer ts.mu.Unlock()
	ts.tiles = g.configuredPluginTiles()
	ps := g.pluginList()
	keep := map[string]bool{}
	for _, t := range ts.tiles {
		keep[t.id] = true
	}
	for id, s := range ts.sheets {
		keep[id] = true
		if p := plugins.Find(ps, s.tile.plugin); p != nil && p.Loaded() && !p.Entry.Disabled {
			s.tile.p = p
		}
	}
	for id := range ts.state {
		if !keep[id] {
			delete(ts.state, id)
		}
	}
	for id := range ts.dirty {
		if !keep[id] {
			delete(ts.dirty, id)
		}
	}
}

// pluginViewsChanged marks the tiles of views a call changed for drawing.
func (g *Gateway) pluginViewsChanged(plugin string, views []string) {
	ts := &g.pluginTiles
	ts.mu.Lock()
	marked := false
	for _, t := range ts.tiles {
		if t.plugin == plugin && slices.Contains(views, t.view) {
			ts.dirty[t.id] = true
			marked = true
		}
	}
	for id, s := range ts.sheets {
		if s.tile.plugin == plugin && slices.Contains(views, s.tile.view) {
			ts.dirty[id] = true
			marked = true
		}
	}
	wake := ts.wake
	ts.mu.Unlock()
	if marked && wake != nil {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

// startPluginTiles removes the tiles of plugins or views no longer
// configured, then draws every configured tile and keeps them current.
func (g *Gateway) startPluginTiles(ctx context.Context) {
	ts := &g.pluginTiles
	ts.mu.Lock()
	if g.surface == nil || ts.cancel != nil || ts.wake == nil {
		ts.mu.Unlock()
		return
	}
	wctx, cancel := context.WithCancel(ctx)
	ts.cancel, ts.done = cancel, make(chan struct{})
	done := ts.done
	ts.mu.Unlock()
	go func() {
		defer close(done)
		g.runSafe("plugin_tiles", nil, func() { g.pluginTileLoop(wctx) })
	}()
}

// stopPluginTiles stops the loop and waits for the draw in flight.
func (g *Gateway) stopPluginTiles(ctx context.Context) {
	ts := &g.pluginTiles
	ts.mu.Lock()
	cancel, done := ts.cancel, ts.done
	ts.cancel, ts.done = nil, nil
	ts.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	select {
	case <-done:
	case <-ctx.Done():
		g.logger.Warn("plugin tiles: the redraw loop did not stop in time", "component", "plugins")
	}
}

func (g *Gateway) pluginTileLoop(ctx context.Context) {
	ts := &g.pluginTiles
	g.removeStalePluginTiles()
	g.placePluginTiles()
	g.markAllPluginTiles()
	tick := time.NewTicker(ts.every)
	defer tick.Stop()
	for {
		g.drawDirtyPluginTiles(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ts.wake:
		case <-tick.C:
			g.markAllPluginTiles()
		}
	}
}

func (g *Gateway) markAllPluginTiles() {
	ts := &g.pluginTiles
	ts.mu.Lock()
	defer ts.mu.Unlock()
	for _, t := range ts.tiles {
		ts.dirty[t.id] = true
	}
	for id := range ts.sheets {
		ts.dirty[id] = true
	}
}

// tileDrawLock is one tile's draw lock and how many hold or wait for it.
type tileDrawLock struct {
	mu    sync.Mutex
	users int
}

// lockDraw waits for the draw of tile id in flight, if any, and keeps
// others out until the returned function is called. A caller holds at most
// one, and never ts.mu while it waits.
func (ts *pluginTileSet) lockDraw(id string) (unlock func()) {
	ts.mu.Lock()
	if ts.drawing == nil {
		ts.drawing = map[string]*tileDrawLock{}
	}
	l := ts.drawing[id]
	if l == nil {
		l = &tileDrawLock{}
		ts.drawing[id] = l
	}
	l.users++
	ts.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		ts.mu.Lock()
		if l.users--; l.users == 0 {
			delete(ts.drawing, id)
		}
		ts.mu.Unlock()
	}
}

// drawDirtyPluginTiles draws every tile marked since it was last drawn,
// one after another in config order. The redraw loop's: someone who waits
// for an answer uses the two below, so that a slow tile of another plugin
// is not theirs to wait for.
func (g *Gateway) drawDirtyPluginTiles(ctx context.Context) {
	g.drawDirtyTiles(ctx, func(pluginTile) bool { return true })
}

// drawChangedPluginTiles draws the marked tiles and sheets of one plugin,
// and returns once those already being drawn are done too.
func (g *Gateway) drawChangedPluginTiles(ctx context.Context, plugin string) {
	g.drawDirtyTiles(ctx, func(t pluginTile) bool { return t.plugin == plugin })
}

// drawPluginTileNow is drawChangedPluginTiles for one tile or sheet.
func (g *Gateway) drawPluginTileNow(ctx context.Context, id string) {
	g.drawDirtyTiles(ctx, func(t pluginTile) bool { return t.id == id })
}

func (g *Gateway) drawDirtyTiles(ctx context.Context, in func(pluginTile) bool) {
	ts := &g.pluginTiles
	ts.mu.Lock()
	var tiles, sheets []pluginTile
	for _, t := range ts.tiles {
		if in(t) {
			tiles = append(tiles, t)
		}
	}
	for _, s := range ts.sheets {
		if in(s.tile) {
			sheets = append(sheets, s.tile)
		}
	}
	ts.mu.Unlock()
	sort.Slice(sheets, func(i, j int) bool { return sheets[i].id < sheets[j].id })
	for _, t := range append(tiles, sheets...) {
		_, _ = g.drawTileIf(ctx, t, func(_ pluginTileState, dirty bool) bool { return dirty })
	}
}

// drawTileIf waits for a draw of t in flight, then draws t when want says
// so from its last draw (the zero state for none) and whether it is
// marked. The mark is taken off only then, so whoever comes to a marked
// tile first draws it and the others wait for that draw. It returns
// whether it drew and why the tile shows an error.
func (g *Gateway) drawTileIf(ctx context.Context, t pluginTile, want func(last pluginTileState, dirty bool) bool) (drawn bool, why error) {
	ts := &g.pluginTiles
	defer ts.lockDraw(t.id)()
	if ctx.Err() != nil {
		return false, nil
	}
	ts.mu.Lock()
	prev := ts.state[t.id]
	s, open := ts.sheets[t.id]
	if (t.sheet && !open) || !want(prev, ts.dirty[t.id]) {
		ts.mu.Unlock()
		return false, nil
	}
	if open {
		t = s.tile // a reload may have changed its plugin
	}
	delete(ts.dirty, t.id)
	ts.mu.Unlock()

	start := time.Now()
	why = g.drawPluginTile(ctx, t)
	st := pluginTileState{at: time.Now()}
	if why != nil {
		st.err = why.Error()
	}
	if took := st.at.Sub(start); took >= pluginTileSlow {
		g.logger.Warn("plugin tile was slow to draw", "component", "plugins", "tile", t.id, "seconds", int(took.Seconds()))
	}
	ts.mu.Lock()
	if _, open := ts.sheets[t.id]; t.sheet && !open {
		// Closed while it was drawn: releaseSheet removes it.
		ts.mu.Unlock()
		return true, nil
	}
	ts.state[t.id] = st
	ts.mu.Unlock()
	if why != nil && prev.err != st.err {
		g.logger.Warn("plugin tile shows an error", "component", "plugins", "tile", t.id, "error", why)
	}
	return true, why
}

// drawPluginTile draws one tile: the plugin's view, or a short note of
// why it cannot be shown. It returns that reason.
func (g *Gateway) drawPluginTile(ctx context.Context, t pluginTile) error {
	title, head, root, span, why := g.renderPluginView(ctx, t)
	if why == nil {
		why = g.putPluginTile(t, title, head, root, span)
		if why == nil {
			return nil
		}
		why = fmt.Errorf("the view is not a scene the home screen can show: %w", why)
	}
	note := surface.Node{"type": "text", "id": surface.PluginNoteID, "style": "caption",
		"value": clipRunes(fmt.Sprintf("%s: %v", t.plugin, why), 1000)}
	if err := g.putPluginTile(t, title, pluginHead{}, note, span); err != nil {
		g.logger.Error("plugin tile could not be drawn", "component", "plugins", "tile", t.id, "error", err)
	}
	return why
}

// renderPluginView runs the view and checks what only the gateway knows:
// the plugin is loaded, declares the view, and every tool the view's rows
// call is one it registers. The scene comes back with its pictures
// resolved.
func (g *Gateway) renderPluginView(ctx context.Context, t pluginTile) (title string, head pluginHead, root surface.Node, span int, err error) {
	title = t.view
	if !t.p.Loaded() {
		return title, pluginHead{}, nil, 0, fmt.Errorf("the plugin is not loaded: %v", t.p.Err)
	}
	for _, v := range t.p.Manifest.Views {
		if v.Name == t.view && v.Title != "" {
			title = v.Title
		}
	}
	if !t.p.HasView(t.view) {
		return title, pluginHead{}, nil, 0, fmt.Errorf("the plugin declares no view %q", t.view)
	}
	if t.p.SheetView(t.view) != t.sheet {
		if t.sheet {
			return title, pluginHead{}, nil, 0, fmt.Errorf("the view %q is not a sheet", t.view)
		}
		return title, pluginHead{}, nil, 0, fmt.Errorf("the view %q is a sheet, opened from a row of another tile: it cannot be a tile (plugins.entries[].tiles)", t.view)
	}
	vctx, cancel := context.WithTimeout(ctx, time.Duration(t.p.Entry.Timeout())*time.Second+pluginTileDrawTimeout)
	defer cancel()
	res, err := t.p.View(vctx, t.view, t.args)
	if err != nil {
		return title, pluginHead{}, nil, 0, err
	}
	if !res.OK {
		return title, pluginHead{}, nil, 0, fmt.Errorf("%s", res.Error)
	}
	if res.Title != "" {
		title = clipRunes(res.Title, 120)
	}
	if err := json.Unmarshal(res.Root, &root); err != nil || root == nil {
		return title, pluginHead{}, nil, 0, fmt.Errorf("the view's root is not a JSON object")
	}
	for _, c := range surface.ListPluginTools(root) {
		if _, ok := t.p.EnabledTool(c.Tool); !ok {
			return title, pluginHead{}, nil, 0, fmt.Errorf("%s calls tool %q, which the plugin does not register", c.Path, c.Tool)
		}
	}
	for _, c := range surface.ListSheetViews(root) {
		if !t.p.SheetView(c.Tool) {
			return title, pluginHead{}, nil, 0, fmt.Errorf("%s opens the view %q, which the plugin does not declare as a sheet", c.Path, c.Tool)
		}
	}
	// Pictures are fetched into the media store (plugin_tiles_images.go);
	// one that cannot be shown is left out, the tile is still drawn.
	root = g.resolvePluginImages(ctx, t, root)
	// A width the view asks for; anything else leaves the usual one.
	if res.Span >= 1 && res.Span <= surface.MaxHomeSpan {
		span = res.Span
	}
	// A short line for the tile's header, and the column of a wide page
	// the tile stacks in (surface/rich_nodes.go).
	head = pluginHead{detail: surface.CleanWidgetDetail(res.Detail), column: surface.CleanWidgetColumn(res.Column)}
	// The tile's size limits (surface/tile_size.go), exactly as the view
	// gives them on every draw; a value out of range is clamped. A sheet
	// is not a tile and has none.
	if !t.sheet {
		size, warnings := surface.CleanSize(surface.TileSize{Width: res.Width, MaxWidth: res.MaxWidth, MaxHeight: res.MaxHeight, Compact: res.Compact})
		head.size = &size
		for _, w := range warnings {
			g.logger.Warn("plugin view's tile size was adjusted", "component", "plugins", "tile", t.id, "warning", w)
		}
	}
	return title, head, root, span, nil
}

// pluginHead is what a view says about its tile beside the title and the
// scene: the header's detail, the column hint and the size limits (nil
// keeps the tile's: the note a failed draw shows is still the same tile).
type pluginHead struct {
	detail string
	column int
	size   *surface.TileSize
}

// putPluginTile stores the tile unless it already shows exactly this.
func (g *Gateway) putPluginTile(t pluginTile, title string, head pluginHead, root surface.Node, span int) error {
	if w, ok := g.surface.HomeWidget(t.id); ok && w.Title == title && w.Detail == head.detail && w.Column == head.column &&
		(head.size == nil || sameTileSize(w.Size, *head.size)) && sameNode(w.Root, root) {
		return nil
	}
	w := &surface.Widget{ID: t.id, Title: title, Detail: head.detail, Column: head.column, Root: root}
	var size *surface.SizeInput
	if head.size != nil {
		size = surface.FullSize(*head.size)
	}
	if _, exists := g.surface.HomeWidget(t.id); !exists && !t.sheet {
		// A new tile starts on the entry's page, in the entry's order,
		// as wide as its view asks. Afterwards its place and width are
		// the owner's to change.
		w.Page, w.Order = g.pluginTilePlace(t.id)
		w.Span = span
	}
	_, err := g.surface.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, PluginDraw: t.plugin, BuiltinOnly: true, Widget: w, Size: size})
	return err
}

// sameTileSize reports whether a tile's stored base size is s.
func sameTileSize(stored *surface.TileSize, s surface.TileSize) bool {
	if stored == nil {
		return s.IsZero()
	}
	return *stored == s
}

// removeStalePluginTiles removes plugin tiles no entry lists any more.
func (g *Gateway) removeStalePluginTiles() {
	ts := &g.pluginTiles
	ts.mu.Lock()
	keep := map[string]bool{}
	for _, t := range ts.tiles {
		keep[t.id] = true
	}
	ts.mu.Unlock()
	snap, err := g.surface.HomeSnapshotFor(true)
	if err != nil {
		g.logger.Warn("plugin tiles: the home screen could not be read", "component", "plugins", "error", err)
		return
	}
	for _, w := range snap.Widgets {
		plugin, _, ok := surface.ParsePluginTileID(w.ID)
		if !ok || keep[w.ID] {
			continue
		}
		if _, err := g.surface.ApplyHome(&surface.Op{Op: surface.OpWidgetRemove, WidgetID: w.ID, PluginDraw: plugin}); err != nil {
			g.logger.Warn("plugin tile no longer configured could not be removed", "component", "plugins", "tile", w.ID, "error", err)
		} else {
			g.logger.Info("plugin tile no longer configured was removed", "component", "plugins", "tile", w.ID)
		}
	}
}

// pluginTileProblems lists the tiles whose last draw showed an error.
func (g *Gateway) pluginTileProblems() []string {
	ts := &g.pluginTiles
	ts.mu.Lock()
	defer ts.mu.Unlock()
	var out []string
	for id, st := range ts.state {
		if st.err != "" {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// sameNode reports whether two scenes encode to the same JSON.
func sameNode(a, b surface.Node) bool {
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && bytes.Equal(x, y)
}

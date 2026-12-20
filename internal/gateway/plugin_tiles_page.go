package gateway

import (
	"slices"
	"strings"

	"conduit/internal/surface"
)

// A plugin entry's `page` (docs/plugins.md): the home page its tiles are
// put on, in the order of `tiles`, so a plugin with several views reads
// as one app, laid out as the entry's `page_layout` says. The page is made when it is missing. Only a new tile is
// placed, and the tiles that already exist when the page is first made:
// after that a tile's place is the owner's, and a tile they moved stays
// where they put it. The tiles the entry lists in `home_tiles` are left
// on the first page.

// placePluginTiles resolves each entry's page, making it when it is
// missing, and notes every tile's place on it.
func (g *Gateway) placePluginTiles() {
	if g.surface == nil {
		return
	}
	for _, p := range g.pluginList() {
		name := surface.CleanPageName(p.Entry.Page)
		if p.Entry.Disabled || name == "" || len(p.Entry.Tiles) == 0 {
			continue
		}
		pages, err := g.surface.HomePages()
		if err != nil {
			g.logger.Warn("plugin tiles: the home pages could not be read", "component", "plugins", "plugin", p.Name(), "error", err)
			continue
		}
		id, made, hasLayout := "", false, false
		for _, pg := range pages {
			if strings.EqualFold(pg.Name, name) {
				id, hasLayout = pg.ID, pg.Base != nil
			}
		}
		if id == "" {
			pg, _, err := g.surface.SetHomePage("", name, 0)
			if err != nil {
				g.logger.Warn("plugin tiles: the page could not be made; the tiles stay on the first page",
					"component", "plugins", "plugin", p.Name(), "page", name, "error", err)
				continue
			}
			id, made = pg.ID, true
			g.logger.Info("plugin tiles: home page made", "component", "plugins", "plugin", p.Name(), "page", name)
		}
		// The entry's page layout goes on a page it made, and on one that
		// has none; a layout the agent set is never replaced.
		if p.Entry.PageLayout != nil && (made || !hasLayout) {
			if _, _, err := g.surface.SetHomePageLayout(id, p.Entry.PageLayout); err != nil {
				g.logger.Warn("plugin tiles: the page layout could not be set", "component", "plugins", "plugin", p.Name(), "page", name, "error", err)
			}
		}
		ts := &g.pluginTiles
		ts.mu.Lock()
		var existing []pluginTile
		order := 0
		for i := range ts.tiles {
			if ts.tiles[i].plugin != p.Name() || slices.Contains(p.Entry.HomeTiles, ts.tiles[i].view) {
				continue
			}
			order++
			ts.tiles[i].page, ts.tiles[i].order = id, order
			existing = append(existing, ts.tiles[i])
		}
		ts.mu.Unlock()
		if !made {
			continue
		}
		// The page is new: the tiles drawn before the entry named a page
		// move to it.
		for _, t := range existing {
			if _, ok := g.surface.HomeWidget(t.id); !ok {
				continue
			}
			order := t.order
			if _, err := g.surface.PlaceHome(surface.Placement{ID: t.id, Page: id, Order: &order}); err != nil {
				g.logger.Warn("plugin tile could not be moved to its page", "component", "plugins", "tile", t.id, "error", err)
			}
		}
	}
}

// pluginTilePlace is the page and order a new tile starts with.
func (g *Gateway) pluginTilePlace(id string) (page string, order int) {
	ts := &g.pluginTiles
	ts.mu.Lock()
	defer ts.mu.Unlock()
	for _, t := range ts.tiles {
		if t.id == id {
			return t.page, t.order
		}
	}
	return "", 0
}

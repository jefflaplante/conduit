package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"sync"
	"time"

	"conduit/internal/auth"
	"conduit/internal/middleware"
	"conduit/internal/plugins"
	"conduit/internal/protocol"
	"conduit/internal/ratelimit"
	"conduit/internal/surface"
)

// Redraw on request (docs/plugins.md, "Redraw"): the owner asks for plugin
// tiles to be drawn again now, without waiting for pluginTileEvery. Two
// ways in, one draw:
//
//   - a surface_refresh frame from one of the owner's clients (Cmd-R in
//     Aegis, a pull on the home screen), for every tile, one page's or one
//     plugin's. The connection is also sent the entities' state again;
//   - POST /api/plugins/redraw with an owner token, which is what
//     `conduit plugins redraw [plugin]` sends.
//
// Tiles the agent draws are left alone: drawing one is a model turn, and
// nobody should pay for a turn by pressing a key.
//
// Two limits keep a held key from running plugins in a loop. Each
// connection or token has a small bucket of requests. And a tile drawn
// within the last pluginRedrawFresh is not drawn again: it is counted as
// fresh, which is what it is.

const (
	// pluginRedrawFresh is how recent a draw makes another one pointless.
	pluginRedrawFresh = 3 * time.Second

	pluginRedrawBurst     = 5
	pluginRedrawPerSecond = 0.5
	pluginRedrawMaxKeys   = 256

	// pluginRedrawPath is the HTTP endpoint. No plugin's own endpoints
	// can sit on it: those end in /ingest or /query, or have /call/ in
	// them.
	pluginRedrawPath = "/api/plugins/redraw"
	// pluginRedrawMaxBody bounds the request's JSON.
	pluginRedrawMaxBody = 4 << 10
)

// pluginRedrawState is the request limiter.
type pluginRedrawState struct {
	once    sync.Once
	buckets *ratelimit.TokenBuckets
}

func (s *pluginRedrawState) limiter() *ratelimit.TokenBuckets {
	s.once.Do(func() {
		s.buckets = ratelimit.NewTokenBuckets(pluginRedrawBurst, pluginRedrawPerSecond, pluginRedrawMaxKeys)
	})
	return s.buckets
}

// pluginRedrawScope narrows a redraw. The zero value is every tile.
type pluginRedrawScope struct {
	// who is the member whose tiles these are, "" for the owner.
	who    string
	page   string // a home page id
	plugin string
	// holder is the connection whose open sheets are drawn too ("" for
	// every open sheet).
	holder string
}

// pluginRedrawResult is how a redraw went.
type pluginRedrawResult struct {
	Drawn  int      `json:"drawn"`
	Fresh  int      `json:"fresh"`
	Failed []string `json:"failed,omitempty"`
}

// redrawPluginTiles draws the tiles in scope now and waits for them.
func (g *Gateway) redrawPluginTiles(ctx context.Context, sc pluginRedrawScope) pluginRedrawResult {
	ts := g.tileSet(sc.who)
	if ts == nil {
		return pluginRedrawResult{}
	}
	if sc.who != "" {
		sc.page = "" // a member's home has one page
	}
	var pages []surface.Page
	if sc.page != "" {
		pages, _ = g.surface.HomePages()
	}
	onPage := func(id string) bool {
		if sc.page == "" {
			return true
		}
		w, ok := g.surface.HomeWidget(id)
		if !ok || len(pages) == 0 {
			return false
		}
		// A tile with no page, or a page that is gone, is on the first.
		page := pages[0].ID
		for _, p := range pages {
			if p.ID == w.Page {
				page = w.Page
			}
		}
		return page == sc.page
	}

	ts.mu.Lock()
	var candidates []pluginTile
	for _, t := range ts.tiles {
		if sc.plugin == "" || t.plugin == sc.plugin {
			candidates = append(candidates, t)
		}
	}
	// Sheets are over the home screen, not on a page of it.
	sheetIDs := make([]string, 0, len(ts.sheets))
	for id, s := range ts.sheets {
		if (sc.plugin == "" || s.tile.plugin == sc.plugin) && (sc.holder == "" || s.holders[sc.holder]) {
			sheetIDs = append(sheetIDs, id)
		}
	}
	sort.Strings(sheetIDs)
	sheets := make([]pluginTile, 0, len(sheetIDs))
	for _, id := range sheetIDs {
		sheets = append(sheets, ts.sheets[id].tile)
	}
	ts.mu.Unlock()

	// The page of a tile is read from the hub, outside ts.mu.
	inScope := candidates[:0:0]
	for _, t := range candidates {
		if onPage(t.id) {
			inScope = append(inScope, t)
		}
	}
	inScope = append(inScope, sheets...)

	// What is fresh is judged per tile, once a draw of it in flight is done.
	var res pluginRedrawResult
	for _, t := range inScope {
		fresh := false
		drawn, why := g.drawTileIf(ctx, ts, t, func(last pluginTileState, dirty bool) bool {
			fresh = !dirty && !last.at.IsZero() && time.Since(last.at) < pluginRedrawFresh
			return !fresh
		})
		if fresh {
			res.Fresh++
		}
		if drawn {
			res.Drawn++
		}
		if why != nil {
			res.Failed = append(res.Failed, t.id)
		}
	}
	g.sendDrawnTiles(ts, false)
	return res
}

func (g *Gateway) sendRefreshed(client *Client, res protocol.SurfaceRefreshed) {
	now := time.Now()
	res.BaseMessage = protocol.BaseMessage{
		Type:      protocol.TypeSurfaceRefreshed,
		ID:        fmt.Sprintf("rf_%d", now.UnixNano()),
		Timestamp: now,
	}
	g.sendToClient(client, &res)
}

// handleSurfaceRefresh answers one surface_refresh. Every frame is
// answered with a surface_refreshed.
func (g *Gateway) handleSurfaceRefresh(ctx context.Context, client *Client, msg *protocol.SurfaceRefresh) {
	reqID := msg.RequestID
	if len(reqID) > 64 {
		reqID = reqID[:64]
	}
	refuse := func(code, why string) {
		g.sendRefreshed(client, protocol.SurfaceRefreshed{RequestID: reqID, Code: code, Message: why})
	}
	ts := g.tilesOf(client)
	if ts == nil {
		refuse(protocol.ItemCodeForbidden, "This connection cannot refresh the home screen")
		return
	}
	if (msg.Scope != "" && msg.Scope != surface.HomeScope) ||
		(msg.Page != "" && !surface.ValidID(msg.Page)) || (msg.Plugin != "" && !surface.ValidID(msg.Plugin)) {
		refuse(protocol.ItemCodeInvalid, "Malformed request")
		return
	}
	if g.surface == nil || g.pluginTiles.wake == nil {
		refuse(protocol.ItemCodeUnavailable, "There are no plugin tiles to refresh")
		return
	}
	if g.draining() {
		refuse(protocol.ItemCodeDraining, "The gateway is restarting")
		return
	}
	if !g.pluginRedraw.limiter().Allow("ws:" + client.ID) {
		refuse(protocol.ItemCodeRateLimited, "Refreshed a moment ago; try again in a few seconds")
		return
	}
	start := time.Now()
	res := g.redrawPluginTiles(ctx, pluginRedrawScope{who: ts.who, page: msg.Page, plugin: msg.Plugin, holder: client.ID})
	// Entities are pushed as they change; a fresh snapshot costs nothing
	// and mends a client that missed one.
	g.resendEntitySnapshot(client)
	g.logger.Info("plugin tiles redrawn on request", "component", "plugins", "client_id", client.ID,
		"page", msg.Page, "plugin", msg.Plugin, "drawn", res.Drawn, "fresh", res.Fresh, "failed", len(res.Failed),
		"duration_ms", time.Since(start).Milliseconds())
	g.sendRefreshed(client, protocol.SurfaceRefreshed{RequestID: reqID, OK: true, Drawn: res.Drawn, Fresh: res.Fresh, Failed: res.Failed})
}

// handlePluginRedraw serves POST /api/plugins/redraw. The body is empty
// or {"plugin": "<name>", "page": "<page id>"}. The answer is
// {"drawn", "fresh", "failed"} with 200, or {"error", "code"} with 400
// invalid_request, 403 not_allowed, 404 not_found (no such plugin with
// tiles), 429 rate_limited or 503 draining / unavailable.
func (g *Gateway) handlePluginRedraw(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	refuse := func(status int, code, msg string) {
		writeJSON(w, status, map[string]string{"error": msg, "code": code})
	}
	info := middleware.GetAuthInfo(r.Context())
	if info == nil {
		refuse(http.StatusForbidden, ingestCodeNotAllowed, "this endpoint requires an owner-role token")
		return
	}
	if role, _ := auth.TokenRole(info.Metadata); !auth.RolePrincipal(role).IsOwner() {
		refuse(http.StatusForbidden, ingestCodeNotAllowed, "this endpoint requires an owner-role token")
		return
	}
	if g.draining() {
		refuse(http.StatusServiceUnavailable, ingestCodeDraining, "the gateway is shutting down")
		return
	}
	if g.surface == nil || g.pluginTiles.wake == nil {
		refuse(http.StatusServiceUnavailable, protocol.ItemCodeUnavailable, "the gateway draws no plugin tiles")
		return
	}
	var req struct {
		Plugin string `json:"plugin"`
		Page   string `json:"page"`
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, pluginRedrawMaxBody+1))
	if err != nil || len(body) > pluginRedrawMaxBody {
		refuse(http.StatusBadRequest, ingestCodeInvalid, "the body could not be read")
		return
	}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			refuse(http.StatusBadRequest, ingestCodeInvalid, "the body must be a JSON object")
			return
		}
	}
	if (req.Plugin != "" && !surface.ValidID(req.Plugin)) || (req.Page != "" && !surface.ValidID(req.Page)) {
		refuse(http.StatusBadRequest, ingestCodeInvalid, "plugin and page must be ids")
		return
	}
	if req.Plugin != "" {
		p := plugins.Find(g.pluginList(), req.Plugin)
		if p == nil || p.Entry.Disabled || len(p.Entry.Tiles) == 0 {
			refuse(http.StatusNotFound, ingestCodeNotFound, "no enabled plugin of that name has tiles")
			return
		}
	}
	if !g.pluginRedraw.limiter().Allow("http:" + info.TokenID) {
		w.Header().Set("Retry-After", "2")
		refuse(http.StatusTooManyRequests, ingestCodeRateLimited, "redrawn a moment ago; try again in a few seconds")
		return
	}
	start := time.Now()
	// The draw outlives a caller that hangs up: the tiles are for the
	// home screen, not for the caller.
	res := g.redrawPluginTiles(context.WithoutCancel(r.Context()), pluginRedrawScope{page: req.Page, plugin: req.Plugin})
	g.logger.Info("plugin tiles redrawn on request", "component", "plugins", "client", info.ClientName,
		"page", req.Page, "plugin", req.Plugin, "drawn", res.Drawn, "fresh", res.Fresh, "failed", len(res.Failed),
		"duration_ms", time.Since(start).Milliseconds())
	writeJSON(w, http.StatusOK, res)
}

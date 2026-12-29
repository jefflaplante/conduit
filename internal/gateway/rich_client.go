package gateway

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"time"

	"conduit/internal/config"
	"conduit/internal/datadir"
	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// Rich-client support: the canvas/widget surface. A rich client (a native
// app rather than the TUI) declares capabilities in client_hello; only
// those clients receive surface ops. Everything here is inert unless
// config.surface.enabled is set.

// initSurface builds the surface hub when enabled and returns it for
// ToolServices (nil when disabled, which also keeps the Canvas and Widget
// tools unregistered).
func (g *Gateway) initSurface(cfg *config.Config) *surface.Hub {
	if !cfg.Surface.Enabled {
		return nil
	}
	lim := surface.DefaultLimits()
	if cfg.Surface.MaxNodes > 0 {
		lim.MaxNodes = cfg.Surface.MaxNodes
	}
	if cfg.Surface.MaxWidgets > 0 {
		lim.MaxWidgets = cfg.Surface.MaxWidgets
	}
	// Node types declared by clients must be known before any saved scene
	// is loaded, or a scene that uses one would be dropped as invalid.
	// A connected client's declarations are never dropped to make room
	// for another's (surface/decl_registry.go).
	surface.SetClientLiveness(g.clientNameConnected)
	if dd, err := datadir.New(cfg.DataDir); err != nil {
		g.logger.Error("client declarations are not saved: cannot resolve the data directory", "error", err)
	} else {
		dir := filepath.Join(dd.Root(), "surface")
		if err := surface.UseClientNodeFile(filepath.Join(dir, "client-nodes.json")); err != nil {
			g.logger.Error("client node declarations were not loaded", "error", err)
		}
		// A saved declaration that no longer passes the checks (a
		// property name reserved since, such as "source") is left out:
		// say which, so the client can be updated.
		for _, u := range surface.UnusableClientNodes() {
			g.logger.Warn("a saved client node declaration is not usable and is left out; the client must declare it again",
				"client", u.Client, "node_type", u.Type, "reason", u.Reason)
		}
		if err := surface.UseClientToolFile(filepath.Join(dir, "client-tools.json")); err != nil {
			g.logger.Error("client tool declarations were not loaded", "error", err)
		}
		if err := surface.UseClientQueueFile(filepath.Join(dir, "client-queue.json")); err != nil {
			g.logger.Error("queued device calls were not loaded", "error", err)
		}
	}
	store := surface.NewStore(lim, cfg.Surface.MaxSessions)
	// Canvases and pinned widgets are kept in the gateway DB, so a restart
	// does not lose what the agent drew (rich_client_surface_store.go).
	store.SetPersister(g.surfaceStore())
	hub := surface.NewHub(store)
	hub.SetDeliverer(g.deliverSurfaceOp)
	// A device call kept for an app that is away (push.go).
	hub.SetQueuedNotifier(func(client, _ string) { g.pushNotify(client) })
	hub.SetTemplateLister(g.surfaceTemplates)
	g.initMedia(cfg)
	hub.SetImageImporter(mediaImporter{g: g})
	hub.SetClientDispatcher(clientDispatcher{g: g})
	g.initSurfaceHome(hub)
	g.initSurfaceViews(hub)
	g.surface = hub
	return hub
}

// SurfaceCapable reports whether the client declared surface.v1.
func (c *Client) SurfaceCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.surface
}

func (c *Client) setSurfaceCapable(v bool) {
	c.mu.Lock()
	c.surface = v
	c.mu.Unlock()
}

func (c *Client) setTemplates(t []surface.Template) {
	c.mu.Lock()
	c.templates = t
	c.mu.Unlock()
}

func (c *Client) offeredTemplates() []surface.Template {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.templates
}

// surfaceTemplates lists the layouts offered by the surface-capable clients
// showing sessionKey, first client to offer a name wins.
func (g *Gateway) surfaceTemplates(sessionKey string) []surface.Template {
	if g.ws == nil || sessionKey == "" {
		return nil
	}
	g.ws.ClientMu.RLock()
	defer g.ws.ClientMu.RUnlock()
	var out []surface.Template
	seen := map[string]struct{}{}
	for _, c := range g.ws.Clients {
		if !c.SurfaceCapable() || !c.Watches(sessionKey) {
			continue
		}
		for _, t := range c.offeredTemplates() {
			if _, dup := seen[t.Name]; dup {
				continue
			}
			seen[t.Name] = struct{}{}
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func surfaceOpMessage(sessionKey string, op *surface.Op) *protocol.SurfaceOp {
	now := time.Now()
	return &protocol.SurfaceOp{
		BaseMessage: protocol.BaseMessage{
			Type:      protocol.TypeSurfaceOp,
			ID:        fmt.Sprintf("so_%d", now.UnixNano()),
			Timestamp: now,
		},
		SessionKey: sessionKey,
		Op:         *op,
	}
}

// deliverSurfaceOp sends op to every surface-capable client whose active
// session is sessionKey. A client whose send buffer is full misses the op,
// sees the revision gap on the next one and asks for a snapshot.
func (g *Gateway) deliverSurfaceOp(sessionKey string, op *surface.Op) int {
	if g.ws == nil {
		return 0
	}
	// The op may change which entities the session's clients are shown.
	g.noteEntitySessionChanged(sessionKey)
	g.ws.ClientMu.RLock()
	targets := make([]*Client, 0, 2)
	for _, c := range g.ws.Clients {
		if c.SurfaceCapable() && c.Watches(sessionKey) {
			targets = append(targets, c)
		}
	}
	g.ws.ClientMu.RUnlock()

	if len(targets) == 0 {
		return 0
	}
	// A few forms: as stored, with flapboards as text, with the health
	// nodes as nodes every client knows, with the media nodes so, or any
	// of them together.
	type form struct{ flap, health, media, rich, layout, compact, bars, forms, wall, timeline, house bool }
	msgs := map[form]*protocol.SurfaceOp{}
	for _, c := range targets {
		f := form{flap: c.FlapCapable(), health: c.HealthCapable(), media: c.MediaNodesCapable(), rich: c.RichCapable(), layout: c.LayoutCapable(), compact: c.CompactCapable(), bars: c.BarsCapable(), forms: c.FormsCapable(), wall: c.CameraWallCapable(), timeline: c.CameraEventsDeclared(), house: c.HouseCapable()}
		msg, ok := msgs[f]
		if !ok {
			msg = surfaceOpMessage(sessionKey, flapOp(c, healthOp(c, mediaOp(c, richOp(c, layoutOp(c, compactOp(c, barsOp(c, formsOp(c, g.wallOp(c, op))))))))))
			msgs[f] = msg
		}
		g.sendToClient(c, msg)
	}
	return len(targets)
}

// surfaceSessionFor resolves the session a surface request refers to and
// checks that client may see it. requested may be empty (use the client's
// active session). The returned key is empty when the client has no session
// yet, which is not an error.
func (g *Gateway) surfaceSessionFor(client *Client, requested string) (string, bool) {
	key := requested
	if key == "" {
		key = client.SessionKey()
	}
	if key == "" {
		return "", true
	}
	if !g.surfaceSessionAllowed(client, key) {
		g.sendErrorToClient(client, key, "forbidden", "This token cannot access that session")
		return "", false
	}
	return key, true
}

// surfaceSessionAllowed reports whether client may see session key. A
// missing session and another user's session are both refused, so the
// answer does not confirm which session keys exist.
func (g *Gateway) surfaceSessionAllowed(client *Client, key string) bool {
	session, err := g.sessions.GetSession(key)
	if err != nil || session == nil || !wsCanAccessSession(client, session) {
		g.logger.Warn("surface session access denied", "client", client.Role, "session_key", key)
		return false
	}
	return true
}

func (g *Gateway) sendSurfaceSnapshot(client *Client, sessionKey string) {
	if g.surface == nil || sessionKey == "" {
		g.sendToClient(client, surfaceOpMessage(sessionKey, &surface.Op{Op: surface.OpSnapshot}))
		return
	}
	g.sendToClient(client, surfaceOpMessage(sessionKey, flapOp(client, healthOp(client, mediaOp(client, richOp(client, layoutOp(client, compactOp(client, barsOp(client, formsOp(client, g.wallOp(client, g.surface.Store().Snapshot(sessionKey))))))))))))
}

// handleClientHello records a rich client's capabilities and, when it
// names a session it may see, attaches it and sends the current surface.
func (g *Gateway) handleClientHello(client *Client, msg *protocol.ClientHello) {
	capable, home, pages, views, info, list := false, false, false, false, false, false
	for _, c := range msg.Capabilities {
		switch c {
		case protocol.CapabilitySessionInfoV1:
			info = true
		case protocol.CapabilitySurfaceV1:
			capable = true
		case protocol.CapabilitySurfaceHomeV1:
			home = true
		case protocol.CapabilitySurfaceHomePagesV1:
			pages = true
		case protocol.CapabilitySurfaceViewsV1:
			views = true
		case protocol.CapabilitySurfaceListV1:
			list = true
		}
	}
	client.setSurfaceCapable(capable && g.surface != nil)
	client.setClientName(msg.Client)
	// The owner's home screen: other tokens never receive it.
	client.setHomeCapable(home && client.Owner && client.SurfaceCapable())
	// A member's own home screen (phase 4), only while their home is on.
	client.setMemberHomeCapable(home && client.SurfaceCapable() && g.memberHomeOn(client.TurnPrincipal()))
	// Row actions on lists are the owner's home screen's (list_actions.go).
	client.setListCapable(list)
	client.setJournalCapable(hasCapability(msg.Capabilities, protocol.CapabilitySurfaceListV2))
	client.setSheetCapable(hasCapability(msg.Capabilities, protocol.CapabilitySurfaceSheetV1))
	client.setHealthCapable(hasCapability(msg.Capabilities, protocol.CapabilitySurfaceHealthV1))
	// Flapboard nodes as stored, not as text (rich_client_flap.go).
	client.setFlapCapable(hasCapability(msg.Capabilities, protocol.CapabilitySurfaceFlapV1))
	// Sliders, playheads and icon buttons as stored (rich_client_media_nodes.go).
	client.setMediaNodesCapable(hasCapability(msg.Capabilities, protocol.CapabilitySurfaceMediaV1))
	// Tile details, row thumbnails and compact charts as stored
	// (rich_client_rich_nodes.go).
	client.setRichCapable(hasCapability(msg.Capabilities, protocol.CapabilitySurfaceRichV1))
	// Tile sizes, page layouts and overrides (rich_client_layout.go).
	client.setLayoutCapable(hasCapability(msg.Capabilities, protocol.CapabilitySurfaceLayoutV1))
	// Links, small round buttons and small covers (rich_client_compact.go).
	client.setCompactCapable(hasCapability(msg.Capabilities, protocol.CapabilitySurfaceCompactV1))
	// Bars under rows, stacked bars and limit lines (rich_client_bars.go).
	client.setBarsCapable(hasCapability(msg.Capabilities, protocol.CapabilitySurfaceBarsV1))
	// Long text and mail fields of forms (rich_client_forms.go).
	client.setFormsCapable(hasCapability(msg.Capabilities, protocol.CapabilitySurfaceFormsV1))
	// Camera walls (rich_client_camera_wall.go).
	client.setCameraWallCapable(hasCapability(msg.Capabilities, protocol.CapabilityCamerasWallV1))
	// The house view (house.go).
	client.setHouseCapable(hasCapability(msg.Capabilities, protocol.CapabilityHouseV1))
	client.setHouseCameras(hasCapability(msg.Capabilities, protocol.CapabilityHouseCamerasV1))
	// Pages only add to the home screen: they mean nothing without it.
	client.setHomePagesCapable(pages)
	// Saved views go with the home screen: the owner's, or the member's own.
	client.setViewsCapable(views && client.SurfaceCapable() && (client.Owner || client.MemberHomeCapable()))
	// Home device state (rich_client_entities.go): owner surface clients
	// that declared it, when home devices are on.
	g.helloEntities(client, hasCapability(msg.Capabilities, protocol.CapabilityEntities))
	// Camera timelines and live detections (camera_detections.go).
	client.setCameraEvents(hasCapability(msg.Capabilities, protocol.CapabilityCamerasEventsV1))
	// Camera nodes (cameras.go): owner surface clients that declared it,
	// when the relay is on.
	g.helloCameras(client, hasCapability(msg.Capabilities, protocol.CapabilityCamerasV1))
	if client.SurfaceCapable() {
		client.setTemplates(surface.SanitizeTemplates(msg.Templates))
	} else {
		client.setTemplates(nil)
	}
	// Node types the client can draw beyond the built-in ones. They change
	// what the agent is told, so only the owner's clients may declare them.
	if client.Owner && client.SurfaceCapable() {
		accepted, rejected, changed := surface.DeclareClientNodes(client.ClientName(), msg.Nodes)
		if changed || len(rejected) > 0 {
			g.logger.Info("client node types", "client", client.ClientName(), "accepted", accepted, "rejected", rejected, "changed", changed)
		}
	}
	g.declareClientTools(client, msg.Tools)
	// Why a turn is waiting (turn_wait.go): any connection.
	client.setTurnWaitCapable(hasCapability(msg.Capabilities, protocol.CapabilityTurnWaitV1))
	// The household space and relay notices (multi-user phase 3).
	g.helloShared(client, hasCapability(msg.Capabilities, protocol.CapabilitySharedV1))
	// Push notifications (push.go): the owner's connections, while the
	// APNs provider runs. Does not depend on the surface.
	g.helloPush(client, hasCapability(msg.Capabilities, protocol.CapabilityPushV1))
	// The shared focus timer (focus.go): the owner's connections. The state
	// goes out now, whatever the surface.
	g.helloFocus(client, hasCapability(msg.Capabilities, protocol.CapabilityFocusV1))
	g.logger.Info("client hello", "client_id", client.ID, "client", msg.Client,
		"version", msg.Version, "surface", client.SurfaceCapable(), "templates", len(client.offeredTemplates()))

	client.setSessionInfoCapable(info)
	// Thread sync (ws_threads.go): the snapshot goes out now, whatever the
	// surface; nothing is sent to a connection that did not declare it.
	g.handleThreadsHello(client, hasCapability(msg.Capabilities, protocol.CapabilityThreadsV1))
	g.handleThreadsLiveHello(client, hasCapability(msg.Capabilities, protocol.CapabilityThreadsLiveV1))
	// The tool policy table (ws_tool_policy.go) does not depend on the
	// surface either.
	g.helloToolPolicy(client, hasCapability(msg.Capabilities, protocol.CapabilityToolPolicyV1))
	if !client.SurfaceCapable() {
		// Session info does not depend on the surface.
		g.sendSessionInfo(client, msg.SessionKey)
		return
	}
	// The home screen does not depend on the session, so it is sent even
	// when the session below is refused.
	g.sendHomeSnapshot(client)
	g.sendMemberHome(client)
	if client.MemberHomeCapable() {
		// Their plugin tiles are drawn while somebody looks.
		g.syncMemberTilesOf(client.TurnPrincipal().ID, true)
	}
	g.sendViews(client)
	key, ok := g.surfaceSessionFor(client, msg.SessionKey)
	if !ok {
		g.sendSessionInfo(client, "")
		return
	}
	if msg.SessionKey != "" {
		client.SetSessionKey(key)
	}
	g.sendSurfaceSnapshot(client, key)
	g.sendSessionInfo(client, key)
}

// handleSurfaceSync answers a snapshot request (attach, session change,
// or a revision gap on the client).
func (g *Gateway) handleSurfaceSync(client *Client, msg *protocol.SurfaceSync) {
	if !client.SurfaceCapable() {
		return
	}
	if msg.Scope == surface.HomeScope {
		g.sendHomeSnapshot(client)
		g.sendMemberHome(client)
		g.resendEntitySnapshot(client)
		return
	}
	key, ok := g.surfaceSessionFor(client, msg.SessionKey)
	if !ok {
		return
	}
	g.sendSurfaceSnapshot(client, key)
	g.resendEntitySnapshot(client)
}

// handleSurfaceEvent turns an activated "action" node into an ordinary user
// turn, so the turn lock, approvals, steering and the transcript apply
// exactly as if the user had typed it. Only actions currently on the
// session's surface are accepted: a stale or invented action id is dropped.
// An action that carries a fixed MQTT publish may be published directly
// instead, without a turn (rich_client_action_mqtt.go).
func (g *Gateway) handleSurfaceEvent(ctx context.Context, client *Client, msg *protocol.SurfaceEvent) {
	if g.surface == nil || !client.SurfaceCapable() {
		return
	}
	if !surface.ValidID(msg.ActionID) || (msg.WidgetID != "" && !surface.ValidID(msg.WidgetID)) {
		g.sendErrorToClient(client, msg.SessionKey, "invalid_request", "Malformed surface event")
		return
	}
	key, ok := g.surfaceSessionFor(client, msg.SessionKey)
	if !ok {
		return
	}
	// A button on a home tile counts for clients that are shown the home
	// screen; the turn still runs in the client's own session.
	// A member's own home tiles count the same way; the owner's shared
	// tiles are read-only for members, so their actions never do.
	onHome := client.HomeCapable() && g.surface.HomeHasAction(msg.ActionID) ||
		client.MemberHomeCapable() && g.memberHomeOn(client.TurnPrincipal()) &&
			g.surface.MemberHomeHasAction(client.TurnPrincipal().ID, msg.ActionID)
	// A button of a plugin's tile that calls one of the plugin's tools is
	// answered here, with no turn (list_actions_input.go), so it needs no
	// session: the home screen is shown before any chat is open.
	// So is a button of the row a slider becomes for a client that does
	// not draw sliders: its id is on no stored tile (surface.SliderStepCall).
	if (onHome || surface.IsPluginTile(msg.WidgetID)) && g.runPluginButton(ctx, client, key, msg) {
		return
	}
	if key == "" || !(onHome || g.surface.Store().HasAction(key, msg.ActionID)) {
		g.sendErrorToClient(client, key, "stale_action", "That control is no longer on screen")
		return
	}

	// Decide first whether this tap is a direct publish at all
	// (rich_client_action_mqtt.go); a nil plan means an ordinary turn.
	plan := g.planDirectPublish(client, key, msg)

	// Same admission rules as a typed chat message (see handleClientRead).
	if g.draining() {
		if plan.direct() {
			g.recordTap(plan.ev, "draining", nil)
		}
		g.sendDrainingNotice(client)
		return
	}
	if plan != nil && g.runDirectPublish(ctx, plan) {
		return
	}

	text := fmt.Sprintf("[surface action] %s", msg.ActionID)
	if msg.WidgetID != "" {
		text += fmt.Sprintf(" (widget %s)", msg.WidgetID)
	}
	chat := &protocol.ChatMessage{
		BaseMessage: protocol.BaseMessage{
			Type:      protocol.TypeChatMessage,
			ID:        msg.ID,
			Timestamp: time.Now(),
		},
		SessionKey: key,
		RequestID:  msg.RequestID,
		Text:       text,
	}
	select {
	case g.ws.MsgSemaphore <- struct{}{}:
		g.goSafe("surface_event", client, func() {
			defer func() { <-g.ws.MsgSemaphore }()
			g.handleWebSocketChat(ctx, client, chat)
		})
	default:
		g.recordWebSocketDrop(client, chat, "msg_semaphore_full")
	}
}

// draining reports whether the gateway is shutting down and refuses new
// requests.
func (g *Gateway) draining() bool {
	return g.shutdownMgr != nil && g.shutdownMgr.IsDraining()
}

// sendDrainingNotice tells a client that its request was not accepted
// because the gateway is restarting.
func (g *Gateway) sendDrainingNotice(client *Client) {
	g.sendToClient(client, map[string]string{
		"type":    "system",
		"content": "Gateway is restarting — not accepting new requests.",
	})
}

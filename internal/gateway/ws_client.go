package gateway

import (
	"context"
	"fmt"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"conduit/internal/auth"
	"conduit/internal/monitoring"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/ratelimit"
	"conduit/internal/surface"
	"conduit/internal/threads"

	"github.com/gorilla/websocket"
)

// Client represents a WebSocket client connection
type Client struct {
	ID      string
	Role    string // "client" or "node"
	UserID  string // user identity for session scoping
	TokenID string // auth token ID used for this connection (for revocation)
	ssh     bool   // a household member's SSH session: no token, checked by its member alone
	// Owner is true when the token's role makes the connection the owner
	// principal (auth.RolePrincipal; conduit-31jg.67/.55). Non-owner clients
	// are confined to their own sessions and cannot approve. TurnPrincipal
	// derives the connection's principal from it.
	Owner bool
	// principal is the connection's principal from its token
	// (auth.TokenPrincipal), set once at connect; read via TurnPrincipal.
	principal principal.Principal
	Conn      *websocket.Conn
	Send      chan []byte

	// CloseFrame carries an out-of-band signal from off-goroutine callers
	// (e.g. RevokeClientByToken running on the auth-revoke hook) asking the
	// send-pump to emit a WebSocket close frame with a specific payload
	// before exiting. The send-pump is the only goroutine that calls
	// Conn.Write*, so routing close frames through here guarantees
	// serialization and avoids the race where a revoker would call
	// WriteControl/Close concurrently with an in-flight WriteMessage on
	// the pump. Buffered size 1: duplicate revokes coalesce harmlessly
	// (first non-blocking send wins, the rest drop). nil on pre-existing
	// test fixtures is tolerated.
	CloseFrame chan []byte

	// conduit-31jg.25: the active session key is written by chat /
	// session-switch goroutines and read by the read-loop teardown and the
	// shutdown breadcrumb, so it lives behind mu. Use SessionKey() /
	// SetSessionKey() (ws_client.go). done is closed when the read loop
	// exits so the send-pump stops instead of leaking until shutdown.
	mu                sync.Mutex
	sessionKey        string
	watched           []string                // sessions this connection has open, newest last (Watches)
	surface           bool                    // declared surface.v1 in client_hello (rich_client.go)
	templates         []surface.Template      // layouts the client offered in client_hello (rich_client.go)
	home              bool                    // owner client that declared surface.home.v1 (rich_client_home.go)
	homePages         bool                    // it also declared surface.home.pages.v1 (rich_client_home.go)
	toolPolicy        bool                    // owner client that declared tool_policy.v1 (ws_tool_policy.go)
	views             bool                    // owner surface client that declared surface.views.v1 (rich_client_views.go)
	list              bool                    // home client that declared surface.list.v1 (list_actions.go)
	listV2            bool                    // also declared surface.list.v2: lists go out as stored (surface/list_legacy.go)
	sheets            bool                    // also declared surface.sheet.v1: it opens plugin sheets (plugin_sheets.go)
	health            bool                    // declared surface.health.v1: rings, spans and range charts go out as stored (surface/health_legacy.go)
	itemLimit         *ratelimit.TokenBuckets // bounds its surface_item_action frames; made on first use
	flap              bool                    // declared "surface.flap.v1": flapboard nodes go out as stored (rich_client_flap.go)
	richNodes         bool                    // declared "surface.rich.v1": tile details, row thumbnails, sheet buttons and compact charts go out as stored (rich_client_rich_nodes.go)
	layout            bool                    // declared "surface.layout.v1": home tile sizes, page layouts and overrides go out (rich_client_layout.go)
	compact           bool                    // declared "surface.compact.v1": links, small round buttons, small covers and wrapping rows go out as stored (rich_client_compact.go)
	bars              bool                    // declared "surface.bars.v1": bars under rows, stacked chart bars and limit lines go out as stored (rich_client_bars.go)
	forms             bool                    // declared "surface.forms.v1": long text and mail fields of forms go out as stored (rich_client_forms.go)
	mediaNodes        bool                    // declared "surface.media.v1": sliders, playheads and icon buttons go out as stored (rich_client_media_nodes.go)
	cameraWall        bool                    // declared "cameras.wall.v1": camera walls go out as stored (rich_client_camera_wall.go)
	cameraEvents      bool                    // declared "cameras.events.v1": timelines as stored, detections as they come (camera_detections.go)
	cameras           bool                    // owner surface client that declared "cameras.v1" (cameras.go)
	pushDeclared      bool                    // declared "push.v1" and may use it (push.go)
	pushActive        bool                    // push.v1: the app said it is in front (push_presence)
	focus             bool                    // owner client that declared "focus.v1" (focus.go)
	house             bool                    // declared "house.v1" (house.go)
	houseCameras      bool                    // declared "house.cameras.v1" (house_cameras.go)
	houses            map[string]struct{}     // the houses it asked for: it is sent their changes
	focusDevice       string                  // the install behind it, as focus_get or focus_update named it
	entities          bool                    // owner surface client that declared "entities" (rich_client_entities.go)
	memberHome        bool                    // member surface client with home on that declared surface.home.v1 (rich_client_member_home.go)
	memberHomeEmptied bool                    // the member's home went off and the client was sent an empty home (watchMembers)
	// roleUntagged: the token has no explicit role and counts as owner by
	// default (auth.TokenRole). Set at connect, never changed.
	roleUntagged bool
	// untaggedHomeWarn logs once that such a token controls home devices.
	untaggedHomeWarn sync.Once
	// entityCmds bounds this connection's entity_command frames
	// (homeEntities.allowCommand); made on first use, guarded by mu.
	entityCmds  *ratelimit.TokenBuckets
	sessionInfo bool // declared session.info.v1 in client_hello (rich_client_session.go)
	// threadsAllowed: declared threads.v1 and its principal may keep
	// threads; threads: it has also been sent its first snapshot, so thread
	// ops reach it (ws_threads.go). Guarded by mu.
	threadsAllowed bool
	// turnWait: declared turn.wait.v1 (turn_wait.go).
	turnWait bool
	threads  bool
	// live: it also negotiated threads.live.v1 (ws_threads_live.go).
	live        bool
	sharedSpace bool     // declared shared.v1 and its principal may share (ws_shared.go)
	clientName  string   // what the client called itself in client_hello, sanitized (rich_client_display.go)
	clientTools []string // tools it declared in client_hello and the gateway accepted (rich_client_calls.go)
	done        chan struct{}
	doneOnce    sync.Once
	// overflowOnce guards closing a client that stopped reading (ws_chat.go).
	overflowOnce sync.Once
	// control bounds the session and command requests one connection may
	// have in flight (runControl). nil on test clients: unbounded.
	control chan struct{}
	// slowControl bounds the slow Home Assistant commands in flight
	// (trySlowControl); made on first use under mu.
	slowControl chan struct{}
	// sharedDeclared: the last client_hello declared shared.v1, whether or
	// not the principal may share (ws_shared.go).
	sharedDeclared bool
	// infoKey is what the last gateway_info said the connection may use
	// ("" until it is sent); mutesKey the last relay_mutes it was sent
	// (ws_members_watch.go). Guarded by mu.
	infoKey  string
	mutesKey string
}

// maxControlInFlight is how many session_switch and command frames of one
// connection are handled at once. Past that the read loop handles them
// itself, which stops it reading more until one finishes.
const maxControlInFlight = 8

// Gone reports whether the connection's read loop has exited.
func (c *Client) Gone() bool {
	select {
	case <-c.Done():
		return true
	default:
		return false
	}
}

// goSafe runs fn on its own goroutine and keeps a panic in it from ending
// the process: a malformed frame from one client must not take down the
// gateway that is also running cron jobs and other channels. The panic is
// logged with its stack.
func (g *Gateway) goSafe(what string, client *Client, fn func()) {
	go g.runSafe(what, client, fn)
}

func (g *Gateway) runSafe(what string, client *Client, fn func()) {
	defer func() {
		if p := recover(); p != nil {
			id := ""
			if client != nil {
				id = client.ID
			}
			g.logger.Error("websocket handler panicked", "handler", what, "client_id", id,
				"panic", fmt.Sprint(p), "stack", string(debug.Stack()))
		}
	}()
	fn()
}

// runControl handles one session or command frame: on its own goroutine
// while the connection has fewer than maxControlInFlight in flight, inline
// otherwise.
func (g *Gateway) runControl(what string, client *Client, fn func()) {
	if client.control == nil {
		g.goSafe(what, client, fn)
		return
	}
	select {
	case client.control <- struct{}{}:
		g.goSafe(what, client, func() {
			defer func() { <-client.control }()
			fn()
		})
	default:
		g.runSafe(what, client, fn)
	}
}

// conduit-31jg.25: synchronized accessors and lifecycle signal for Client.

// SessionKey returns the client's active session key. Safe for concurrent use.
func (c *Client) SessionKey() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionKey
}

// SetSessionKey updates the client's active session key. Safe for concurrent use.
func (c *Client) SetSessionKey(key string) {
	c.mu.Lock()
	c.sessionKey = key
	c.watchLocked(key)
	c.mu.Unlock()
}

// Watch opens a session on the connection without making it the active
// one.
func (c *Client) Watch(key string) {
	c.mu.Lock()
	c.watchLocked(key)
	c.mu.Unlock()
}

// watchIfRoom opens a session on the connection like Watch, except that it
// refuses (false) instead of forgetting the oldest session when the
// connection already has maxWatchedSessions open: a saved view opened by
// the user must not silently close a conversation the client is showing.
func (c *Client) watchIfRoom(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if key == c.sessionKey {
		return true
	}
	for _, k := range c.watched {
		if k == key {
			return true
		}
	}
	if len(c.watched) >= c.watchCapLocked() {
		return false
	}
	c.watched = append(c.watched, key)
	return true
}

// maxWatchedSessions bounds how many sessions one connection keeps open.
const maxWatchedSessions = 16

// watchLocked records that the connection has key open. A client that
// keeps several conversations going at once (threads in a rich client,
// tabs in the TUI) has several; the active key is only the one it used
// last. The oldest is forgotten beyond maxWatchedSessions.
func (c *Client) watchLocked(key string) {
	if key == "" {
		return
	}
	for i, k := range c.watched {
		if k == key {
			c.watched = append(c.watched[:i], c.watched[i+1:]...)
			break
		}
	}
	c.watched = append(c.watched, key)
	if n := c.watchCapLocked(); len(c.watched) > n {
		c.watched = c.watched[len(c.watched)-n:]
	}
}

// watchCapLocked is how many sessions the connection may keep open: 16,
// and for a threads.v1 connection room for every open thread on top
// (threads.MaxOpen), so opening all of them never closes one it shows.
// c.mu is held.
func (c *Client) watchCapLocked() int {
	if c.threads {
		return maxWatchedSessions + threads.MaxOpen
	}
	return maxWatchedSessions
}

// WatchedSessions returns the sessions the connection has open.
func (c *Client) WatchedSessions() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.watched...)
}

// Watches reports whether the connection has the session open: it is the
// active one, or one the connection used earlier and may still be showing
// (a background thread). Surface ops and session info for a watched
// session are delivered to the connection, which sorts them by session.
func (c *Client) Watches(key string) bool {
	if key == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sessionKey == key {
		return true
	}
	for _, k := range c.watched {
		if k == key {
			return true
		}
	}
	return false
}

// Done returns a channel that is closed once the client's read loop has
// exited (peer gone, read error, deadline). The send-pump selects on it so
// it does not outlive the connection.
func (c *Client) Done() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done == nil {
		c.done = make(chan struct{})
	}
	return c.done
}

// markDone closes Done(). Idempotent.
func (c *Client) markDone() {
	c.doneOnce.Do(func() {
		c.mu.Lock()
		if c.done == nil {
			c.done = make(chan struct{})
		}
		close(c.done)
		c.mu.Unlock()
	})
}

// handleWebSocket handles WebSocket connections with authentication.
// This stays on *Gateway because it is the HTTP handler entry point and
// needs orchestrator-level access to auth (wsAuthenticator), metrics, tools,
// skills, and the channel manager for the initial GatewayInfo frame. It
// hands off to WebSocketService for connection-state bookkeeping.
func (g *Gateway) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	// The handshake is timed from here to the first gateway_info being
	// queued; a refusal on the way counts as an error.
	handshakeStart := time.Now()
	handshake := monitoring.OutcomeError
	defer func() {
		monitoring.Perf().WSHandshake.At(handshake).ObserveSince(handshakeStart)
	}()

	// Check WebSocket connection limit before doing any work
	if g.ws.WSConnCount.Load() >= MaxWebSocketConnections {
		http.Error(w, "Too many WebSocket connections", http.StatusServiceUnavailable)
		g.logger.Warn("WebSocket connection rejected: limit reached",
			"current", g.ws.WSConnCount.Load(),
			"max", MaxWebSocketConnections)
		return
	}

	// Authenticate the WebSocket upgrade request
	authResult := g.auth.WSAuthenticator.Authenticate(r)
	if !authResult.Authenticated {
		g.auth.WSAuthenticator.RejectUpgrade(w, authResult.Error)
		return
	}

	// Multi-user phase 1: a member token connects only while its member is
	// registered and enabled; a member-role token without a valid member
	// principal never connects (it must not fall back to another role).
	connPrincipal, refused := g.wsConnectPrincipal(authResult.AuthInfo.ClientName, authResult.AuthInfo.TokenID, authResult.AuthInfo.Metadata)
	if refused {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	// Build response header for protocol negotiation
	var responseHeader http.Header
	if authResult.ResponseProtocol != "" {
		responseHeader = http.Header{
			"Sec-WebSocket-Protocol": []string{authResult.ResponseProtocol},
		}
	}

	role, explicitRole := auth.TokenRole(authResult.AuthInfo.Metadata)
	if g.openWebSocket(w, r, responseHeader, wsSignIn{
		principal: connPrincipal, name: authResult.AuthInfo.ClientName, tokenID: authResult.AuthInfo.TokenID,
		role: role, explicitRole: explicitRole,
	}) {
		handshake = monitoring.OutcomeOK
	}
}

// wsSignIn is who a WebSocket connection was opened for.
type wsSignIn struct {
	principal    principal.Principal
	name         string // the client's name
	tokenID      string // "" for a member's SSH session, which has no token
	ssh          bool   // a member's SSH session (ssh_member.go)
	role         string
	explicitRole bool
}

// openWebSocket upgrades a request that was let in and serves the
// connection for in. It reports whether it did.
func (g *Gateway) openWebSocket(w http.ResponseWriter, r *http.Request, responseHeader http.Header, in wsSignIn) bool {
	// Atomically increment and check the connection count.
	// Re-check after increment to handle races between the Load() above and now.
	if count := g.ws.WSConnCount.Add(1); count > MaxWebSocketConnections {
		g.ws.WSConnCount.Add(-1)
		http.Error(w, "Too many WebSocket connections", http.StatusServiceUnavailable)
		g.logger.Warn("WebSocket connection rejected (race): limit reached",
			"current", count-1,
			"max", MaxWebSocketConnections)
		return false
	}

	conn, err := g.ws.Upgrader.Upgrade(w, r, responseHeader)
	if err != nil {
		g.ws.WSConnCount.Add(-1) // Decrement on upgrade failure
		g.logger.Error("WebSocket upgrade error", "error", err)
		return false
	}

	if !in.explicitRole {
		g.logger.Warn("token has no role; treating it as owner — tag it with `conduit token set-role`",
			"client", in.name, "token_id", in.tokenID, "default_role", in.role)
	}

	client := &Client{
		ID:           fmt.Sprintf("client_%d", time.Now().UnixNano()),
		Role:         in.name,                                // Store authenticated client name
		UserID:       wsConnectUserID(in.principal, in.name), // Default user identity from auth
		TokenID:      in.tokenID,                             // Track token for revocation
		Owner:        in.principal.IsOwner(),
		principal:    in.principal,
		ssh:          in.ssh,
		roleUntagged: !in.explicitRole,
		Conn:         conn,
		Send:         make(chan []byte, 256),
		CloseFrame:   make(chan []byte, 1),
		control:      make(chan struct{}, maxControlInFlight),
	}

	g.ws.ClientMu.Lock()
	g.ws.Clients[client.ID] = client
	clientCount := len(g.ws.Clients)
	g.ws.ClientMu.Unlock()

	// Update metrics
	if g.monitoring.MetricsCollector != nil {
		g.monitoring.MetricsCollector.UpdateWebSocketConnections(clientCount)
	}

	g.logger.Info("client connected", "client_id", client.ID, "auth", in.name, "role", in.role)

	// Send enriched gateway info to client (ws_members_watch.go sends it
	// again when what a member may use changes).
	g.sendGatewayInfo(client)

	// Handle client in separate goroutines.
	// Use g.lifecycleCtx() (gateway lifecycle) instead of r.Context() because the HTTP request
	// context is cancelled when this handler returns, which happens immediately
	// after spawning these goroutines.
	//
	// conduit-31jg.25: both goroutines are tracked so WebSocketService.Stop
	// can wait for them; if Stop already began, tear the conn down instead.
	if !g.ws.Track(2) {
		g.ws.ClientMu.Lock()
		delete(g.ws.Clients, client.ID)
		g.ws.ClientMu.Unlock()
		g.ws.WSConnCount.Add(-1)
		_ = conn.Close()
		return true
	}
	go func() {
		defer g.ws.Untrack()
		g.handleClientWrite(client)
	}()
	go func() {
		defer g.ws.Untrack()
		g.handleClientRead(g.lifecycleCtx(), client)
	}()
	return true
}

// handleTokenRevocation closes all WebSocket connections authenticated with the
// given token. This is called by TokenStorage.OnRevoke as a best-effort
// operation -- errors from already-closing connections are silently ignored.
//
// The name stays on *Gateway (per conduit-23rz) to keep the symbol stable for
// existing callers and tests. It delegates to WebSocketService.
func (g *Gateway) handleTokenRevocation(tokenID string) {
	// Devices registered through the token stop getting notifications.
	g.pushForgetToken(tokenID)
	if g.ws == nil {
		return
	}
	n := g.ws.RevokeClientByToken(tokenID)
	if n > 0 {
		g.logger.Info("closed connections for revoked token",
			"connection_count", n,
			"token_id", tokenID)
	}
}

// handleClientRead handles incoming messages from a WebSocket client
func (g *Gateway) handleClientRead(ctx context.Context, client *Client) {
	defer func() {
		// conduit-31jg.25: stop the send-pump now rather than at gateway shutdown.
		client.markDone()

		// SPAR reflection: fire low-confidence (Go-only) reflection on WS disconnect
		// for substantive sessions. This runs before cleanup so the session data is
		// still available.
		if sk := client.SessionKey(); sk != "" {
			reflCtx, reflCancel := context.WithTimeout(g.lifecycleCtx(), 5*time.Second)
			g.reflectOnSessionEnd(reflCtx, sk)
			reflCancel()
		}

		g.ws.ClientMu.Lock()
		delete(g.ws.Clients, client.ID)
		clientCount := len(g.ws.Clients)
		g.ws.ClientMu.Unlock()

		// A device call waiting on this connection cannot be answered now.
		g.failClientCalls(client)
		// The sheets it held open are let go (plugin_sheets.go).
		g.releaseClientSheets(client)
		// Nor can its entity confirmations be used; stop pushing to it.
		g.forgetEntityClient(client)

		// Sessions this connection asked to be stopped when nobody has
		// them open start their grace period now.
		g.armDisconnectStops(client)

		// Decrement active WebSocket connection count
		g.ws.WSConnCount.Add(-1)

		// Update metrics
		if g.monitoring.MetricsCollector != nil {
			g.monitoring.MetricsCollector.UpdateWebSocketConnections(clientCount)
		}

		client.Conn.Close()
		g.logger.Debug("client disconnected", "client_id", client.ID)
	}()

	// Set message size limit to prevent DoS via large messages, plus read
	// deadline + pong handler so half-open peers are reaped (conduit-31jg.25).
	g.ws.PrepareRead(client, g.config.WebSocket.GetMaxMessageSize())

	for {
		message, err := g.ws.ReadMessage(client, g.config.WebSocket.GetMaxMessageSize())
		if err == nil {
			g.ws.ExtendReadDeadline(client)
		}
		if err != nil {
			if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				g.logger.Debug("client closed connection normally", "client_id", client.ID)
			} else {
				g.logger.Warn("WebSocket read error", "client_id", client.ID, "error", err)
			}
			break
		}

		parsed, err := protocol.ParseMessage(message)
		if err != nil {
			countFrameReceived(nil, len(message))
			g.logger.Warn("failed to parse message", "client_id", client.ID, "error", err)
			continue
		}
		countFrameReceived(parsed, len(message))
		// A member disabled since the last frame loses the connection now,
		// before the frame is handled (multi-user phase 1).
		if g.wsMemberGone(client) {
			break
		}

		switch msg := parsed.(type) {
		case *protocol.ChatMessage:
			if g.shutdownMgr != nil && g.shutdownMgr.IsDraining() {
				g.sendToClient(client, map[string]string{
					"type":    "system",
					"content": "Gateway is restarting — not accepting new requests.",
				})
				continue
			}
			select {
			case g.ws.MsgSemaphore <- struct{}{}:
				g.goSafe("chat", client, func() {
					defer func() { <-g.ws.MsgSemaphore }()
					g.handleWebSocketChat(ctx, client, msg)
				})
			default:
				g.recordWebSocketDrop(client, msg, "msg_semaphore_full")
			}
		case *protocol.CommandMessage:
			g.runControl("command", client, func() { g.handleWebSocketCommand(ctx, client, msg) })
		case *protocol.SessionSwitch:
			g.runControl("session_switch", client, func() { g.handleWebSocketSessionSwitch(client, msg) })
		case *protocol.ClientHello:
			g.handleClientHello(client, msg)
		case *protocol.SurfaceSync:
			g.handleSurfaceSync(client, msg)
		case *protocol.SurfaceEvent:
			g.handleSurfaceEvent(ctx, client, msg)
		case *protocol.SurfaceCheck:
			g.runControl("surface_check", client, func() { g.handleSurfaceCheck(client, msg) })
		case *protocol.ClientResult:
			// Inline (it is one map lookup), but panic-guarded like the
			// other frame handlers.
			g.runSafe("client_result", client, func() { g.handleClientResult(client, msg) })
		case *protocol.SurfaceDismiss:
			g.runControl("surface_dismiss", client, func() { g.handleSurfaceDismiss(client, msg) })
		case *protocol.SurfaceItemAction:
			g.runControl("surface_item_action", client, func() { g.handleSurfaceItemAction(client, msg) })
		case *protocol.SurfaceItemUndo:
			g.runControl("surface_item_undo", client, func() { g.handleSurfaceItemUndo(client, msg) })
		case *protocol.SurfaceCompose:
			g.runControl("surface_compose", client, func() { g.handleSurfaceCompose(client, msg) })
		case *protocol.SurfaceSheetOpen:
			g.runControl("surface_sheet_open", client, func() { g.handleSurfaceSheetOpen(ctx, client, msg) })
		case *protocol.SurfaceSheetClose:
			g.runControl("surface_sheet_close", client, func() { g.handleSurfaceSheetClose(client, msg) })
		case *protocol.SurfaceBoardAction:
			g.runControl("surface_board_action", client, func() { g.handleSurfaceBoardAction(client, msg) })
		case *protocol.SurfaceRefresh:
			g.runControl("surface_refresh", client, func() { g.handleSurfaceRefresh(ctx, client, msg) })
		case *protocol.SurfaceSlider:
			g.handleSurfaceSlider(ctx, client, msg)
		case *protocol.SurfacePlace:
			g.runControl("surface_place", client, func() { g.handleSurfacePlace(client, msg) })
		case *protocol.SurfaceReset:
			g.runControl("surface_reset", client, func() { g.handleSurfaceReset(client, msg) })
		case *protocol.ToolPolicySet:
			g.runControl("tool_policy_set", client, func() { g.handleToolPolicySet(ctx, client, msg) })
		case *protocol.SurfaceViewShow:
			g.runControl("surface_view_show", client, func() { g.handleSurfaceViewShow(client, msg) })
		case *protocol.EntityCommand:
			g.handleEntityCommand(client, msg)
		case *protocol.SharedList:
			g.runControl("shared_list", client, func() { g.handleSharedList(client, msg) })
		case *protocol.SharedGet:
			g.runControl("shared_get", client, func() { g.handleSharedGet(client, msg) })
		case *protocol.SharedDelete:
			g.runControl("shared_delete", client, func() { g.handleSharedDelete(client, msg) })
		case *protocol.RelayMute:
			g.runControl("relay_mute", client, func() { g.handleRelayMute(client, msg) })
		case *protocol.PushPresence:
			g.handlePushPresence(client, msg)
		case *protocol.PushRegister:
			g.runControl("push_register", client, func() { g.handlePushRegister(ctx, client, msg) })
		case *protocol.PushUnregister:
			g.runControl("push_unregister", client, func() { g.handlePushUnregister(ctx, client, msg) })
		case *protocol.PushTest:
			g.runControl("push_test", client, func() { g.handlePushTest(ctx, client, msg) })
		case *protocol.PushResolve:
			g.runControl("push_resolve", client, func() { g.handlePushResolve(client, msg) })
		case *protocol.HouseGet:
			g.runSafe("house_get", client, func() { g.handleHouseGet(client, msg) })
		case *protocol.HousePlace:
			// On the read loop, so one device's changes apply in order.
			g.runSafe("house_place", client, func() { g.handleHousePlace(ctx, client, msg) })
		case *protocol.HouseUnplace:
			g.runSafe("house_unplace", client, func() { g.handleHouseUnplace(ctx, client, msg) })
		case *protocol.HouseEntities:
			g.runSafe("house_entities", client, func() { g.handleHouseEntities(client, msg) })
		case *protocol.FocusGet:
			g.runSafe("focus_get", client, func() { g.handleFocusGet(ctx, client, msg) })
		case *protocol.FocusUpdate:
			// On the read loop, so one device's changes apply in order.
			g.runSafe("focus_update", client, func() { g.handleFocusUpdate(ctx, client, msg) })
		case *protocol.FocusActivityToken:
			g.runSafe("focus_activity_token", client, func() { g.handleFocusActivityToken(ctx, client, msg) })
		case *protocol.ThreadSync:
			g.runSafe("thread_sync", client, func() { g.handleThreadSync(client, msg) })
		case *protocol.ThreadUpdate:
			// Changes from one connection apply in arrival order: they are
			// handled here, on the read loop (short transactions).
			g.runSafe("thread_update", client, func() { g.handleThreadUpdate(client, msg) })
		case *protocol.ThreadHistoryRequest:
			g.runControl("thread_history", client, func() { g.handleThreadHistory(client, msg) })
		case *protocol.ThreadMessageGet:
			g.runControl("thread_message_get", client, func() { g.handleThreadMessageGet(client, msg) })
		case *protocol.ThreadArchivedRequest:
			g.runControl("thread_archived", client, func() { g.handleThreadArchived(client, msg) })
		case *protocol.ThreadSettingsRequest:
			g.runSafe("thread_settings", client, func() { g.handleThreadSettings(client, msg) })
		case *protocol.ThreadMemosRequest:
			g.runControl("thread_memos", client, func() { g.handleThreadMemos(client, msg) })
		case *protocol.ThreadMemoGet:
			g.runControl("thread_memo_get", client, func() { g.handleThreadMemoGet(client, msg) })
		case *protocol.ThreadMemoDelete:
			g.runSafe("thread_memo_delete", client, func() { g.handleThreadMemoDelete(client, msg) })
		case *protocol.HealthCheck:
			g.sendToClient(client, &protocol.HealthCheck{
				BaseMessage: protocol.BaseMessage{
					Type:      protocol.TypeHealthCheck,
					ID:        fmt.Sprintf("health_%d", time.Now().UnixNano()),
					Timestamp: time.Now(),
				},
				Status: "ok",
			})
		default:
			g.logger.Debug("unhandled message type", "client_id", client.ID, "type", fmt.Sprintf("%T", msg))
		}
	}
}

// handleClientWrite is a thin wrapper that delegates to WebSocketService.
// Kept on *Gateway only so the goroutine-spawn call site in handleWebSocket
// reads naturally; the actual loop lives on WebSocketService.
func (g *Gateway) handleClientWrite(client *Client) {
	g.ws.HandleClientWrite(client)
}

package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"conduit/internal/protocol"
	"conduit/internal/shared"
	"conduit/internal/version"
)

// Keeping rich clients' view of the household current without a
// reconnect (docs/rich-client.md, "Members"). The registry changes in
// another process (`conduit member ...`), so the gateway learns of it
// from members.Store.Generation, read by the member watcher's tick
// (watchMembers, once a second) and only while a connection that can be
// affected is open: a member's, or an owner's that declared shared.v1.
// An install without members and without such a client reads nothing.
//
//   - gateway_info is sent again to a connection when what it says the
//     connection may use changed (infoKey): a member's features and tool
//     count (memory, sharing, home, grants none <-> some) and whether
//     they may see cameras; for the owner,
//     whether there is a household. Nothing else (a guest's expiry coming
//     closer, a renamed member) re-sends it. A member's home screen is
//     sent again with it.
//   - A registry change is acted on once it has been quiet for a whole
//     tick, so a burst of CLI commands sends one frame.
//   - A shared.v1 connection whose person may now share is started
//     (shared_items, relay_mutes) after that gateway_info; one that may no
//     longer is stopped.
//   - relay_mutes is sent again when the list a connection was last sent
//     changed for any reason other than a mute (which sends it at once):
//     a member removed and purged (`member remove --purge` writes
//     shared.db from the CLI), renamed, or member names hidden or shown.
//     Writes to shared.db are noticed from its files' size and time.

// wireWatch is what the member watcher last acted on.
type wireWatch struct {
	mu        sync.Mutex
	tickGen   uint64 // registry generation seen at the last tick
	doneGen   uint64 // registry generation last acted on
	storeMark string // household database stamp last acted on
}

// gatewayInfo builds client's gateway_info.
func (g *Gateway) gatewayInfo(client *Client) *protocol.GatewayInfo {
	var toolCount, skillCount int
	if g.tools != nil {
		toolCount = len(g.tools.GetAvailableTools())
	}
	if g.skillsManager != nil {
		if skills, err := g.skillsManager.GetAvailableSkills(context.Background()); err == nil {
			skillCount = len(skills)
		}
	}
	var uptime int64
	if g.monitoring != nil && g.monitoring.GatewayMetrics != nil {
		uptime = int64(g.monitoring.GatewayMetrics.GetUptime().Seconds())
	}
	now := time.Now()
	info := &protocol.GatewayInfo{
		BaseMessage:   protocol.BaseMessage{Type: protocol.TypeGatewayInfo, ID: fmt.Sprintf("gi_%d", now.UnixNano()), Timestamp: now},
		AssistantName: g.config.Agent.Name,
		Version:       version.Info(),
		GitCommit:     version.GitCommit,
		UptimeSeconds: uptime,
		ModelAliases:  g.getModelAliases(),
		ToolCount:     toolCount,
		SkillCount:    skillCount,
	}
	if key := g.gatewayID(); key != "" {
		info.GatewayID = key
	}
	info.LAN = g.lanInfo(client)      // lan_route.go
	g.describePrincipal(client, info) // multi-user phase 1
	// Thread sync: present exactly when a hello declaring threads.v1 from
	// this connection would be honoured (threadsOffered), so a client
	// knows whether to wait for the snapshot.
	// Memo frames are served under the same gate (threadGate).
	if g.threadsOffered(client) {
		info.Supports = []string{protocol.CapabilityThreadsV1, protocol.CapabilityThreadMemosV1, protocol.CapabilityThreadsLiveV1,
			protocol.CapabilityTurnWaitV1} // turn_wait.go: whoever chats may wait
	}
	// Row actions on home tile lists (list_actions.go): the owner's
	// connections, when the queue is there to take them.
	if client.Owner && g.surface != nil && g.itemActions.q != nil {
		info.Supports = append(info.Supports, protocol.CapabilitySurfaceListV1, protocol.CapabilitySurfaceListV2)
		// Sheets (plugin_sheets.go) ride on the same queue.
		info.Supports = append(info.Supports, protocol.CapabilitySurfaceSheetV1)
	}
	// Refresh (plugin_redraw.go): the owner's connections, when there are
	// plugin tiles to draw.
	if client.Owner && g.surface != nil && g.pluginTiles.wake != nil {
		info.Supports = append(info.Supports, protocol.CapabilitySurfaceRefreshV1)
	}
	if client.TurnPrincipal().IsMember() {
		info.Supports = append(info.Supports, g.memberTileSupports(client)...)
	}
	// The tool policy table: owner tokens, when it can be changed live.
	if client.Owner && g.policyEng != nil && g.settingsUsable() {
		info.Supports = append(info.Supports, protocol.CapabilityToolPolicyV1)
	}
	// Flapboard nodes (rich_client_flap.go): any connection the surface
	// serves.
	if g.surface != nil {
		info.Supports = append(info.Supports, protocol.CapabilitySurfaceFlapV1)
		// Sliders, playheads and icon buttons (rich_client_media_nodes.go).
		info.Supports = append(info.Supports, protocol.CapabilitySurfaceMediaV1)
		// Tile details, row thumbnails, sheet buttons and compact charts
		// (rich_client_rich_nodes.go).
		info.Supports = append(info.Supports, protocol.CapabilitySurfaceRichV1)
		// Tile sizes, page layouts and rules (rich_client_layout.go).
		info.Supports = append(info.Supports, protocol.CapabilitySurfaceLayoutV1)
		// Links, small round buttons and small covers (rich_client_compact.go).
		info.Supports = append(info.Supports, protocol.CapabilitySurfaceCompactV1)
		// Bars under rows, stacked bars and limit lines (rich_client_bars.go).
		info.Supports = append(info.Supports, protocol.CapabilitySurfaceBarsV1)
		// Long text and mail fields of forms (rich_client_forms.go).
		info.Supports = append(info.Supports, protocol.CapabilitySurfaceFormsV1)
	}
	// Cameras (cameras.go): owner connections, when the relay is on.
	if g.camerasOffered(client) {
		info.Supports = append(info.Supports, protocol.CapabilityCamerasV1, protocol.CapabilityCamerasWallV1, protocol.CapabilityCamerasQualityV1)
	}
	// What the cameras detected (camera_detections.go): the owner's, and a
	// member's with the recordings switch.
	if g.detectionsOffered(client) {
		info.Supports = append(info.Supports, protocol.CapabilityCamerasEventsV1)
	}
	if g.footageOffered(client) {
		info.Supports = append(info.Supports, protocol.CapabilityCamerasFootageV1)
	}
	// Push notifications (push.go), when APNs is on.
	if g.pushOffered(client) {
		info.Supports = append(info.Supports, protocol.CapabilityPushV1)
	}
	// The house view (house.go), once a plan is stored.
	if g.houseOffered(client) {
		info.Supports = append(info.Supports, protocol.CapabilityHouseV1)
	}
	// The shared focus timer (focus.go).
	if g.focusOffered(client) {
		info.Supports = append(info.Supports, protocol.CapabilityFocusV1)
	}
	return info
}

// infoKey is what info tells client it may use: a member's features,
// plugins and tool count; for anyone else whether there is a household; for both the
// protocols it supports.
func (g *Gateway) infoKey(client *Client, info *protocol.GatewayInfo) string {
	supports := strings.Join(info.Supports, ",")
	if client.TurnPrincipal().IsMember() {
		raw, _ := json.Marshal(struct {
			F *protocol.GatewayFeatures
			T int
			P []string
		}{info.Features, info.ToolCount, info.Plugins})
		return "member:" + string(raw) + ";supports:" + supports
	}
	return fmt.Sprintf("household:%t;supports:%s", g.members.HasHousehold(), supports)
}

// sendGatewayInfo sends client its gateway_info (on connect).
func (g *Gateway) sendGatewayInfo(client *Client) {
	info := g.gatewayInfo(client)
	key := g.infoKey(client, info)
	client.mu.Lock()
	client.infoKey = key
	client.mu.Unlock()
	g.sendToClient(client, info)
}

// resendGatewayInfo sends client its gateway_info again when what it may
// use changed since the last one.
func (g *Gateway) resendGatewayInfo(client *Client) {
	client.mu.Lock()
	old := client.infoKey
	client.mu.Unlock()
	if old == "" {
		return // the connection has not been sent its first one yet
	}
	info := g.gatewayInfo(client)
	key := g.infoKey(client, info)
	if key == old {
		return
	}
	client.mu.Lock()
	client.infoKey = key
	client.mu.Unlock()
	g.sendToClient(client, info)
	// What a member's home screen shows follows the same switches (a
	// camera tile with the cameras switch, "Unavailable" without), so it
	// goes out again with them.
	if client.TurnPrincipal().IsMember() {
		g.sendMemberHome(client)
		g.sendMemberHouses(client)
	}
}

// wireTargets returns the connections a household change can affect: every
// member's, and the owner's that declared shared.v1.
func (g *Gateway) wireTargets() []*Client {
	if g.ws == nil {
		return nil
	}
	g.ws.ClientMu.RLock()
	defer g.ws.ClientMu.RUnlock()
	var out []*Client
	for _, c := range g.ws.Clients {
		if c.Gone() {
			continue
		}
		if p := c.TurnPrincipal(); p.IsMember() || (p.IsOwner() && c.SharedDeclared()) {
			out = append(out, c)
		}
	}
	return out
}

// checkClientWire is the member watcher's household step (see above).
func (g *Gateway) checkClientWire() {
	targets := g.wireTargets()
	if len(targets) == 0 {
		return
	}
	// A member's answer to a plugin's notice and a plugin reload change
	// what they have, like the registry.
	gen := g.members.Generation() + g.memberPlugins.changeCount()
	mark := ""
	for _, c := range targets {
		if c.SharedCapable() {
			mark = g.household.storeMark()
			break
		}
	}
	w := &g.wire
	w.mu.Lock()
	settled := gen == w.tickGen
	w.tickGen = gen
	registry := settled && gen != w.doneGen
	if registry {
		w.doneGen = gen
	}
	store := mark != w.storeMark
	w.storeMark = mark
	w.mu.Unlock()
	if !registry && !store {
		return
	}
	for _, c := range targets {
		p := c.TurnPrincipal()
		if p.IsMember() && g.memberRefusal(p) != nil {
			continue // checkMemberConnections is closing it
		}
		if registry {
			g.resendGatewayInfo(c)
		}
		g.refreshShared(c, registry)
	}
}

// refreshShared starts or stops client's household frames when its
// person's sharing changed (registry changes only), and otherwise sends
// its mutes again when they changed.
func (g *Gateway) refreshShared(client *Client, registry bool) {
	if !client.SharedDeclared() {
		return
	}
	on, was := g.sharingOn(client.TurnPrincipal()), client.SharedCapable()
	switch {
	case registry && on && !was:
		client.setSharedCapable(true)
		g.startShared(client)
	case registry && !on && was:
		client.setSharedCapable(false)
	case on && was:
		g.sendRelayMutesIf(client, true)
	}
}

// storeMark is a stamp of the household database files (size and
// modification time of shared.db and its WAL), "" when there are none. It
// changes whenever anything writes to the database, another process
// included.
func (h *household) storeMark() string {
	if h == nil || h.dir == "" {
		return ""
	}
	var b strings.Builder
	for _, name := range []string{shared.DBFile, shared.DBFile + "-wal"} {
		if fi, err := os.Stat(filepath.Join(h.dir, name)); err == nil {
			fmt.Fprintf(&b, "%s:%d:%d;", name, fi.Size(), fi.ModTime().UnixNano())
		}
	}
	return b.String()
}

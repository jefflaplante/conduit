package gateway

import (
	"context"

	"conduit/internal/auth"
	"conduit/internal/members"
	"conduit/internal/middleware"
	"conduit/internal/principal"
	"conduit/internal/protocol"
)

// WebSocket side of household members (multi-user design, phase 1).

// memberUserPrefix prefixes a member's session user ID on WebSocket
// ("principal:m_ana"), so every device of one member shares an identity and
// no other token's free-form client name can equal it (design 5.1).
const memberUserPrefix = "principal:"

// wsConnectPrincipal resolves a connecting token's principal and decides
// whether it may connect: a member token needs a valid member principal
// whose member is registered and enabled. Refusals are audited.
func (g *Gateway) wsConnectPrincipal(clientName, tokenID string, md map[string]string) (principal.Principal, bool) {
	p := auth.TokenPrincipal(md)
	role, _ := auth.TokenRole(md)
	if role == auth.RoleMember && !p.IsMember() {
		g.logger.Warn("websocket refused: member token without a valid member principal", "client", clientName, "token_id", tokenID)
		return p, true
	}
	if err := g.memberRefusal(p); err != nil {
		g.logger.Warn("websocket refused: member may not connect", "principal", p.ID, "token_id", tokenID, "error", err)
		g.auditMember(members.Event{Event: members.EventIngressRefused, Principal: p.ID, Channel: "websocket", Reason: err.Error()})
		return p, true
	}
	return p, false
}

// wsConnectUserID is a new connection's user identity: the token's client
// name, or principal:<id> for a member.
func wsConnectUserID(p principal.Principal, clientName string) string {
	if p.IsMember() {
		return memberUserPrefix + p.ID
	}
	return clientName
}

// wsMemberGone closes a member's connection when the member was disabled,
// removed or expired since it connected, and reports whether it did. The
// periodic token re-check (wsTokenCheck) catches the same between frames.
func (g *Gateway) wsMemberGone(client *Client) bool {
	p := client.TurnPrincipal()
	if !p.IsMember() {
		return false
	}
	err := g.memberRefusal(p)
	if err == nil {
		return false
	}
	g.logger.Info("closing member connection", "client_id", client.ID, "principal", p.ID, "reason", err)
	g.auditMember(members.Event{Event: members.EventIngressRefused, Principal: p.ID, Channel: "websocket", Reason: err.Error()})
	closeClient(client, middleware.CloseForbidden, "member access revoked")
	return true
}

// describePrincipal adds who the connection acts for to gateway_info, so a
// client can show a member what they can use instead of inferring it from
// refusals (design 5.9). An install without members sends the frame
// exactly as before.
func (g *Gateway) describePrincipal(client *Client, info *protocol.GatewayInfo) {
	p := client.TurnPrincipal()
	if !p.IsMember() {
		if g.hasMembers() {
			info.Principal = &protocol.PrincipalInfo{ID: p.ID, Kind: string(p.Kind)}
		}
		return
	}
	pi := &protocol.PrincipalInfo{ID: p.ID, Kind: string(p.Kind)}
	memory, sharing, home, reminders, photos := false, false, false, false, false
	var shared []principal.SkillInfo
	if m, err := g.members.Lookup(p.ID); err == nil {
		pi.DisplayName = m.DisplayName
		memory = m.MemoryOn()
		sharing = m.Limits.Sharing
		home = m.HomeOn()
		reminders = m.RemindersOn()
		photos = photosOn(m) && g.photosFor(p)
		shared = g.memberSkillList(m)
	}
	info.Principal = pi
	// Members have no owner features; the household space and relay
	// notices (phase 3, shared.v1) follow the member's sharing switch, the
	// member's own home screen and granted devices (phase 4) the home
	// switch (and, for devices, home devices running and a grant).
	info.Features = &protocol.GatewayFeatures{SharedSpace: sharing, Relay: sharing,
		HomeScreen: home && g.surface != nil, Entities: home && g.memberEntitiesOn(p), MediaUpload: photos,
		Voice: g.voiceFor(p)}
	info.Features.HomePages, info.Features.SavedViews = info.Features.HomeScreen, info.Features.HomeScreen
	// Which plugins keep records for this member and take them from their
	// devices (member_plugins_device.go).
	info.Plugins = g.memberPlugins.devicePlugins(p.ID)
	// Counts describe what this connection can use, not the owner's setup.
	info.ToolCount = g.memberToolCount(p, memory, sharing, home, reminders, photos, shared)
	info.SkillCount = len(shared)
}

// memberToolCount is how many tools member p can use: the member
// allowlist, narrowed to the enabled tools, to memory, sharing, home,
// reminders and photos on or off, and to the skills shared with them.
func (g *Gateway) memberToolCount(p principal.Principal, memory, sharing, home, reminders, photos bool, shared []principal.SkillInfo) int {
	ctx := principal.WithHome(principal.WithSharing(principal.WithMemory(principal.With(context.Background(), p), memory), sharing), home)
	ctx = principal.WithSkills(principal.WithPhotos(principal.WithReminders(ctx, reminders), photos), shared)
	if g.tools == nil {
		n := 0
		for _, name := range principal.MemberTools() {
			if principal.ToolAllowedIn(ctx, p, name) {
				n++
			}
		}
		return n
	}
	n := g.memberPlugins.toolCount(p.ID)
	for name := range g.tools.GetAvailableToolsAll() {
		if principal.ToolAllowedIn(ctx, p, name) {
			n++
		}
	}
	return n
}

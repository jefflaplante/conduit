package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"conduit/internal/approval"
	"conduit/internal/channels"
	channelsTelegram "conduit/internal/channels/telegram"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/shared"
	"conduit/internal/textfold"
	"conduit/internal/tools/types"
)

// Household frames for rich clients (multi-user phase 3; protocol
// messages_shared.go, docs/rich-client.md). A connection gets them only
// when it declared shared.v1 and its principal may share now; every
// frame re-checks that, so a member whose sharing is turned off (or who
// is disabled) stops receiving them at once. Its requests are refused
// with not_allowed while its principal may not share; a connection that
// never declared shared.v1 is sent nothing at all.

// initHousehold builds the household service and connects it to the
// gateway: change notices and relay notices to WebSocket clients, relay
// notices to paired Telegram chats, the approval manager and the agent's
// name.
func (g *Gateway) initHousehold(logger *slog.Logger) *household {
	h := newHousehold(g.members, g.auditMember, logger)
	h.notify = g.notifySharedChange
	h.mutesChanged = g.pushRelayMutes
	h.deliver = g.deliverRelay
	h.reachable = g.relayReachable
	if g.approvals != nil {
		h.approvals = g.approvals
	}
	// Sender handles are keyed by a key derived from the token secret, so
	// they survive restarts (household_handles.go).
	if g.auth != nil && g.auth.AuthStorage != nil {
		if k := g.auth.AuthStorage.DeriveKey(handleKeyPurpose); k != nil {
			h.handleKey = k
		}
	}
	h.agentName = func() string {
		if g.config != nil && g.config.Agent.Name != "" {
			return g.config.Agent.Name
		}
		return "the assistant"
	}
	return h
}

// SharedCapable reports whether the client receives household frames.
func (c *Client) SharedCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sharedSpace
}

func (c *Client) setSharedCapable(v bool) {
	c.mu.Lock()
	c.sharedSpace = v
	if !v {
		c.mutesKey = ""
	}
	c.mu.Unlock()
}

// SharedDeclared reports whether the client's last hello declared shared.v1.
func (c *Client) SharedDeclared() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sharedDeclared
}

// sharingOn reports whether p may share now (false without a household).
func (g *Gateway) sharingOn(p principal.Principal) bool {
	return g.household != nil && g.household.sharingOn(p)
}

// sharedRequest decides whether a household request from client is
// served: yes when its principal may share now; when it declared shared.v1
// but may not, it is answered shared_result not_allowed; a client that
// never declared shared.v1 is not answered at all, as before.
func (g *Gateway) sharedRequest(client *Client, requestID string) bool {
	if !client.SharedDeclared() {
		return false
	}
	if !g.sharingOn(client.TurnPrincipal()) {
		g.sendSharedResult(client, requestID, errNoSharing)
		return false
	}
	return true
}

// helloShared records the shared.v1 capability and sends the first
// shared_items and relay_mutes. A connection whose principal may not share
// is sent nothing (its requests are refused); the member watcher starts it
// when that changes (ws_members_watch.go).
func (g *Gateway) helloShared(client *Client, declared bool) {
	client.mu.Lock()
	client.sharedDeclared = declared
	client.mu.Unlock()
	ok := declared && g.sharingOn(client.TurnPrincipal())
	client.setSharedCapable(ok)
	if ok {
		g.startShared(client)
	}
}

// startShared sends a connection that may now share its first household
// frames: the items it can see, then its mutes. Relay is available to
// everyone who may share (the owner may always relay to a member, and a
// member with sharing on may be relayed to by the owner), so both go
// together.
func (g *Gateway) startShared(client *Client) {
	g.sendSharedItems(client, "", "")
	g.sendRelayMutes(client)
}

// relayMutesFrame is p's relay_mutes frame, with senders as p may see
// them (handles when names are hidden).
func (g *Gateway) relayMutesFrame(p principal.Principal) (*protocol.RelayMutes, error) {
	_, relay := g.household.For(p)
	if relay == nil {
		return nil, errNoSharing
	}
	people, err := relay.Mutes(context.Background())
	if err != nil {
		return nil, err
	}
	frame := &protocol.RelayMutes{BaseMessage: sharedFrameBase(protocol.TypeRelayMutes, "rlm"),
		Mutes: make([]protocol.RelayMuteEntry, 0, len(people))}
	for _, m := range people {
		frame.Mutes = append(frame.Mutes, protocol.RelayMuteEntry{Sender: m.ID, Name: m.DisplayName})
	}
	return frame, nil
}

// mutesKeyOf is what a relay_mutes frame says, for telling whether a
// connection already has it.
func mutesKeyOf(f *protocol.RelayMutes) string {
	raw, _ := json.Marshal(f.Mutes)
	return string(raw)
}

// sendRelayMutes sends client its principal's mutes.
func (g *Gateway) sendRelayMutes(client *Client) {
	g.sendRelayMutesIf(client, false)
}

// sendRelayMutesIf sends client its principal's mutes; with onlyChanged,
// only when they differ from the last list it was sent.
func (g *Gateway) sendRelayMutesIf(client *Client, onlyChanged bool) {
	frame, err := g.relayMutesFrame(client.TurnPrincipal())
	if err != nil {
		g.logger.Warn("household: cannot read relay mutes", "component", "members", "client_id", client.ID, "error", err)
		return
	}
	key := mutesKeyOf(frame)
	client.mu.Lock()
	same := client.mutesKey == key
	client.mutesKey = key
	client.mu.Unlock()
	if onlyChanged && same {
		return
	}
	g.sendToClient(client, frame)
}

// pushRelayMutes sends p's mutes to every shared.v1 connection of p's
// (after a mute or unmute from any device or the Relay tool).
func (g *Gateway) pushRelayMutes(p principal.Principal) {
	for _, c := range g.sharedTargets(map[string]bool{p.ID: true}, false) {
		g.sendRelayMutes(c)
	}
}

func sharedFrameBase(t protocol.MessageType, prefix string) protocol.BaseMessage {
	now := time.Now()
	return protocol.BaseMessage{Type: t, ID: fmt.Sprintf("%s_%d", prefix, now.UnixNano()), Timestamp: now}
}

func (g *Gateway) sendSharedResult(client *Client, requestID string, err error) {
	res := &protocol.SharedResult{BaseMessage: sharedFrameBase(protocol.TypeSharedResult, "shr"), RequestID: requestID, OK: err == nil}
	if err != nil {
		res.Code, res.Message = sharedErrorCode(err), err.Error()
	}
	g.sendToClient(client, res)
}

func sharedErrorCode(err error) string {
	switch {
	case errors.Is(err, shared.ErrNotFound), errors.Is(err, errNoPerson):
		return "not_found"
	case errors.Is(err, shared.ErrNotAllowed), errors.Is(err, errNoSharing):
		return "not_allowed"
	case errors.Is(err, shared.ErrKind), errors.Is(err, errAmbiguous):
		// A name two people share is the request's fault: use the handle.
		return "invalid_request"
	}
	return "unavailable"
}

// sendSharedItems answers shared_list (and the hello).
func (g *Gateway) sendSharedItems(client *Client, requestID, kind string) {
	svc, _ := g.household.For(client.TurnPrincipal())
	if svc == nil {
		g.sendSharedResult(client, requestID, errNoSharing)
		return
	}
	items, err := svc.List(context.Background(), kind, shared.MaxListResults)
	if err != nil {
		g.sendSharedResult(client, requestID, err)
		return
	}
	frame := &protocol.SharedItems{BaseMessage: sharedFrameBase(protocol.TypeSharedItems, "shi"), RequestID: requestID,
		Items: []json.RawMessage{}}
	for _, it := range items {
		if raw, err := json.Marshal(it); err == nil {
			frame.Items = append(frame.Items, raw)
		}
	}
	g.sendToClient(client, frame)
}

func (g *Gateway) handleSharedList(client *Client, msg *protocol.SharedList) {
	if !g.sharedRequest(client, msg.RequestID) {
		return
	}
	g.sendSharedItems(client, msg.RequestID, msg.Kind)
}

func (g *Gateway) handleSharedGet(client *Client, msg *protocol.SharedGet) {
	if !g.sharedRequest(client, msg.RequestID) {
		return
	}
	svc, _ := g.household.For(client.TurnPrincipal())
	it, err := svc.Get(context.Background(), msg.ItemID)
	if err != nil {
		g.sendSharedResult(client, msg.RequestID, err)
		return
	}
	raw, err := json.Marshal(it)
	if err != nil {
		g.sendSharedResult(client, msg.RequestID, errHouseholdDown)
		return
	}
	g.sendToClient(client, &protocol.SharedItem{BaseMessage: sharedFrameBase(protocol.TypeSharedItem, "sht"),
		RequestID: msg.RequestID, Item: raw})
}

// handleSharedDelete deletes for the connection's person: the store
// allows the author, or the owner for any item the owner can see. It is
// audited like the tool (tool "Shared", no session).
func (g *Gateway) handleSharedDelete(client *Client, msg *protocol.SharedDelete) {
	if !g.sharedRequest(client, msg.RequestID) {
		return
	}
	svc, _ := g.household.For(client.TurnPrincipal())
	g.sendSharedResult(client, msg.RequestID, svc.Delete(withClientAction(context.Background()), msg.ItemID))
}

// handleRelayMute mutes or unmutes for the connection's person. A change
// sends relay_mutes to all of the person's shared.v1 connections (this one
// included) before the shared_result.
func (g *Gateway) handleRelayMute(client *Client, msg *protocol.RelayMute) {
	if !g.sharedRequest(client, msg.RequestID) {
		return
	}
	_, relay := g.household.For(client.TurnPrincipal())
	g.sendSharedResult(client, msg.RequestID, relay.Mute(withClientAction(context.Background()), msg.Sender, msg.Muted))
}

// sharedTargets returns the shared.v1 connections of the principals in
// targets (all: everyone who may share), each still allowed to share.
func (g *Gateway) sharedTargets(targets map[string]bool, all bool) []*Client {
	if g.ws == nil {
		return nil
	}
	g.ws.ClientMu.RLock()
	var out []*Client
	for _, c := range g.ws.Clients {
		if c.SharedCapable() && (all || targets[c.TurnPrincipal().ID]) {
			out = append(out, c)
		}
	}
	g.ws.ClientMu.RUnlock()
	kept := out[:0]
	for _, c := range out {
		if g.household.sharingOn(c.TurnPrincipal()) {
			kept = append(kept, c)
		}
	}
	return kept
}

// notifySharedChange sends shared_changed (id and kind of change only) to
// the connections of the people who can see the item or could before.
func (g *Gateway) notifySharedChange(targets map[string]bool, all bool, itemID, change string) {
	for _, c := range g.sharedTargets(targets, all) {
		g.sendToClient(c, &protocol.SharedChanged{BaseMessage: sharedFrameBase(protocol.TypeSharedChanged, "shc"),
			ItemID: itemID, Change: change})
	}
}

// relayTelegramChats returns the Telegram adapters and the recipient's
// paired chats on them.
func (g *Gateway) relayTelegramChats(to principal.Principal) (adapters []string, chats []string) {
	if g.channelManager == nil || g.sessions == nil {
		return nil, nil
	}
	for id, a := range g.channelManager.GetAdapters() {
		if a.Type() == "telegram" {
			adapters = append(adapters, id)
		}
	}
	if len(adapters) == 0 {
		return nil, nil
	}
	chats, err := channelsTelegram.PrincipalUserIDs(g.sessions.DB(), to.ID)
	if err != nil {
		g.logger.Warn("household: cannot read the recipient's paired chats", "component", "members", "to", to.ID, "error", err)
		return nil, nil
	}
	return adapters, chats
}

// relayReachable reports whether to has a channel for relay notices now.
func (g *Gateway) relayReachable(to principal.Principal) bool {
	if len(g.sharedTargets(map[string]bool{to.ID: true}, false)) > 0 {
		return true
	}
	adapters, chats := g.relayTelegramChats(to)
	return len(adapters) > 0 && len(chats) > 0
}

// deliverRelay sends a relay notice to every channel of to and returns
// how many took it.
func (g *Gateway) deliverRelay(_ context.Context, to principal.Principal, n relayNotice) (int, error) {
	sent := 0
	c, err := g.household.caller(to)
	if err != nil {
		return 0, err
	}
	// The sender as the recipient may see them (names hidden: "a
	// household member", and the recipient's handle for them).
	n.FromName = c.nameOf(n.From)
	n.Agent = textfold.DropFormat(n.Agent)
	// The recipient's phone hears about it too (push.go); the text stays
	// on the gateway.
	g.pushRelay(to)
	for _, cl := range g.sharedTargets(map[string]bool{to.ID: true}, false) {
		g.sendToClient(cl, &protocol.RelayNotice{BaseMessage: sharedFrameBase(protocol.TypeRelayNotice, "rln"),
			From: c.idFor(n.From), FromName: n.FromName, Agent: n.Agent, Text: n.Text, At: n.At.Format(time.RFC3339)})
		sent++
	}
	adapters, chats := g.relayTelegramChats(to)
	var lastErr error
	line := n.line()
	if channels.SanitizeOutgoingText(line) != line {
		// The chat would show something other than what was confirmed.
		if len(adapters) > 0 && len(chats) > 0 {
			lastErr = errRelayText
		}
		adapters = nil
	}
	for _, a := range adapters {
		for _, chat := range chats {
			err := g.channelManager.SendMessageSync(&protocol.OutgoingMessage{
				BaseMessage: protocol.BaseMessage{Type: protocol.TypeOutgoingMessage, ID: fmt.Sprintf("relay_%d", time.Now().UnixNano()), Timestamp: time.Now()},
				ChannelID:   a,
				UserID:      chat,
				Text:        line,
				// Rendered verbatim, like an approval notice: the text
				// is exactly what the sender confirmed.
				Metadata: map[string]string{approval.MetaNotice: "1"},
			})
			if err != nil {
				lastErr = err
				continue
			}
			sent++
		}
	}
	return sent, lastErr
}

var _ types.Household = (*household)(nil)

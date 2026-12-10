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
// is disabled) stops receiving them at once.

// initHousehold builds the household service and connects it to the
// gateway: change notices and relay notices to WebSocket clients, relay
// notices to paired Telegram chats, the approval manager and the agent's
// name.
func (g *Gateway) initHousehold(logger *slog.Logger) *household {
	h := newHousehold(g.members, g.auditMember, logger)
	h.notify = g.notifySharedChange
	h.deliver = g.deliverRelay
	h.reachable = g.relayReachable
	if g.approvals != nil {
		h.approvals = g.approvals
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
	c.mu.Unlock()
}

// sharedClient reports whether client may receive household frames now.
func (g *Gateway) sharedClient(client *Client) bool {
	return client.SharedCapable() && g.household.sharingOn(client.TurnPrincipal())
}

// helloShared records the shared.v1 capability and sends the first
// shared_items. A connection whose principal may not share is left as it
// was: nothing is sent.
func (g *Gateway) helloShared(client *Client, declared bool) {
	ok := declared && g.household != nil && g.household.sharingOn(client.TurnPrincipal())
	client.setSharedCapable(ok)
	if ok {
		g.sendSharedItems(client, "", "")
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
	case errors.Is(err, shared.ErrKind):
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
	if !g.sharedClient(client) {
		return
	}
	g.sendSharedItems(client, msg.RequestID, msg.Kind)
}

func (g *Gateway) handleSharedGet(client *Client, msg *protocol.SharedGet) {
	if !g.sharedClient(client) {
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
	if !g.sharedClient(client) {
		return
	}
	svc, _ := g.household.For(client.TurnPrincipal())
	g.sendSharedResult(client, msg.RequestID, svc.Delete(withClientAction(context.Background()), msg.ItemID))
}

func (g *Gateway) handleRelayMute(client *Client, msg *protocol.RelayMute) {
	if !g.sharedClient(client) {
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
	// household member", id "member").
	n.FromName = c.nameOf(n.From)
	n.Agent = textfold.DropFormat(n.Agent)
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

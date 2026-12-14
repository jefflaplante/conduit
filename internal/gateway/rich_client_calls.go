package gateway

import (
	"encoding/json"
	"fmt"
	"time"

	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// Tools a rich client declares (surface/client_tools.go) and the calls the
// agent makes to them through the Device tool. The gateway does not know
// what a tool does: it keeps the declarations, finds the connected clients
// that offer a tool, passes the call on and returns their answers.

// clientNameConnected reports whether an owner client of this name is
// connected, for the declaration registries.
func (g *Gateway) clientNameConnected(name string) bool {
	if g.ws == nil || name == "" {
		return false
	}
	g.ws.ClientMu.RLock()
	defer g.ws.ClientMu.RUnlock()
	for _, c := range g.ws.Clients {
		if c.Owner && c.SurfaceCapable() && c.ClientName() == name {
			return true
		}
	}
	return false
}

func (c *Client) setClientTools(names []string) {
	c.mu.Lock()
	c.clientTools = names
	c.mu.Unlock()
}

func (c *Client) offersClientTool(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, n := range c.clientTools {
		if n == name {
			return true
		}
	}
	return false
}

// declareClientTools records what an owner client says the agent can do
// through it. The descriptions reach the model and a call acts on the
// user's device, so no other connection may declare tools.
func (g *Gateway) declareClientTools(client *Client, tools []surface.ClientTool) {
	if !client.Owner || !client.SurfaceCapable() {
		client.setClientTools(nil)
		return
	}
	accepted, rejected, changed := surface.DeclareClientTools(client.ClientName(), tools)
	client.setClientTools(accepted)
	if changed || len(rejected) > 0 {
		g.logger.Info("client tools", "client", client.ClientName(), "accepted", accepted, "rejected", rejected, "changed", changed)
	}
	// What was kept for this client while it was away (client_queue.go).
	if g.surface != nil && len(accepted) > 0 {
		target := surface.ClientTarget{Key: client.ID, Name: client.ClientName()}
		if sent := g.surface.DeliverQueued(target); sent > 0 {
			g.logger.Info("queued device calls delivered", "client", client.ClientName(), "calls", sent)
		}
	}
}

type clientDispatcher struct{ g *Gateway }

// Targets lists the connected owner clients that declared tool.
func (d clientDispatcher) Targets(tool, sessionKey string) []surface.ClientTarget {
	g := d.g
	if g.ws == nil {
		return nil
	}
	g.ws.ClientMu.RLock()
	defer g.ws.ClientMu.RUnlock()
	var out []surface.ClientTarget
	for _, c := range g.ws.Clients {
		if !c.Owner || !c.SurfaceCapable() || !c.offersClientTool(tool) {
			continue
		}
		out = append(out, surface.ClientTarget{
			Key:     c.ID,
			Name:    c.ClientName(),
			Watches: sessionKey != "" && c.Watches(sessionKey),
		})
	}
	return out
}

// Send hands one call to the connection target names. It reports true
// only when the frame was queued for that connection: a connection that is
// gone, or whose buffer is full (it is closed, like any client that has
// stopped reading), gets false, and the hub may try another client.
func (d clientDispatcher) Send(target surface.ClientTarget, call surface.OutgoingCall) bool {
	g := d.g
	if g.ws == nil {
		return false
	}
	g.ws.ClientMu.RLock()
	client := g.ws.Clients[target.Key]
	g.ws.ClientMu.RUnlock()
	if client == nil {
		return false
	}
	now := time.Now()
	frame := &protocol.ClientCall{
		BaseMessage: protocol.BaseMessage{
			Type:      protocol.TypeClientCall,
			ID:        fmt.Sprintf("cc_%d", now.UnixNano()),
			Timestamp: now,
		},
		CallID: call.ID,
		Tool:   call.Tool,
		Args:   call.Args,
	}
	if !call.QueuedAt.IsZero() {
		at := call.QueuedAt
		frame.QueuedAt = &at
	}
	data, err := json.Marshal(frame)
	if err != nil {
		return false
	}
	select {
	case <-client.done:
		return false
	default:
	}
	if !queueFrame(client, frameClientCall, data) {
		g.dropSlowClient(client)
		return false
	}
	return true
}

// failClientCalls ends the calls waiting on a connection that has closed.
func (g *Gateway) failClientCalls(client *Client) {
	if g.surface == nil {
		return
	}
	if n := g.surface.FailClientCalls(client.ID); n > 0 {
		g.logger.Info("device calls ended by a disconnect", "client", client.ClientName(), "calls", n)
	}
}

// handleClientResult hands a client's answer to the call that is waiting
// for it. An answer nobody is waiting for (late, or from a connection the
// call was not sent to) is dropped.
func (g *Gateway) handleClientResult(client *Client, msg *protocol.ClientResult) {
	if g.surface == nil || !client.Owner {
		return
	}
	if !g.surface.ResolveClientCall(client.ID, msg.CallID, msg.OK, msg.Text, msg.Error) {
		g.logger.Debug("client result ignored", "client", client.ClientName(), "call_id", msg.CallID)
	}
}

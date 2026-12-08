package gateway

import (
	"fmt"
	"path/filepath"
	"time"

	"conduit/internal/config"
	"conduit/internal/datadir"
	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// Tools a rich client declares (surface/client_tools.go) and the calls the
// agent makes to them through the Device tool. The gateway does not know
// what a tool does: it keeps the declarations, finds the connected clients
// that offer a tool, passes the call on and returns their answers.

func (g *Gateway) initClientTools(cfg *config.Config, hub *surface.Hub) {
	if dd, err := datadir.New(cfg.DataDir); err != nil {
		g.logger.Error("client tool declarations are not saved: cannot resolve the data directory", "error", err)
	} else if err := surface.UseClientToolFile(filepath.Join(dd.Root(), "surface", "client-tools.json")); err != nil {
		g.logger.Error("client tool declarations were not loaded", "error", err)
	}
	hub.SetClientDispatcher(clientDispatcher{g: g})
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

// Send passes one call to the connection target names.
func (d clientDispatcher) Send(target surface.ClientTarget, callID, tool string, args map[string]interface{}) bool {
	g := d.g
	if g.ws == nil {
		return false
	}
	g.ws.ClientMu.RLock()
	var client *Client
	for _, c := range g.ws.Clients {
		if c.ID == target.Key {
			client = c
			break
		}
	}
	g.ws.ClientMu.RUnlock()
	if client == nil {
		return false
	}
	now := time.Now()
	g.sendToClient(client, &protocol.ClientCall{
		BaseMessage: protocol.BaseMessage{
			Type:      protocol.TypeClientCall,
			ID:        fmt.Sprintf("cc_%d", now.UnixNano()),
			Timestamp: now,
		},
		CallID: callID,
		Tool:   tool,
		Args:   args,
	})
	return true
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

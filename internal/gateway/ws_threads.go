package gateway

import (
	"context"
	"fmt"
	"time"

	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/threads"
)

// threads.v1 connections: capability, delivery, snapshots and Main.

// ThreadsCapable reports whether the connection keeps the gateway's thread
// list (declared threads.v1, and its principal may chat).
func (c *Client) ThreadsCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.threads
}

func (c *Client) setThreadsCapable(v bool) {
	c.mu.Lock()
	c.threads = v
	if !v {
		c.threadKeys = nil
	}
	c.mu.Unlock()
}

// setThreadKeys records the sessions of the principal's open threads: the
// connection watches all of them (Watches), so their session info, canvas
// ops and stop-on-disconnect follow every device. At most threads.MaxOpen,
// apart from the 16 sessions it opened itself.
func (c *Client) setThreadKeys(byID map[string]string) {
	c.mu.Lock()
	if c.threads {
		c.threadKeys = byID
	}
	c.mu.Unlock()
}

// putThreadKey records (key != "") or forgets one thread's session.
func (c *Client) putThreadKey(id, key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.threads {
		return
	}
	if c.threadKeys == nil {
		c.threadKeys = map[string]string{}
	}
	if key == "" {
		delete(c.threadKeys, id)
		return
	}
	if len(c.threadKeys) >= threads.MaxOpen {
		if _, ok := c.threadKeys[id]; !ok {
			return
		}
	}
	c.threadKeys[id] = key
}

// watchesThreadLocked reports whether key is one of the connection's
// thread sessions. c.mu must be held.
func (c *Client) watchesThreadLocked(key string) bool {
	for _, k := range c.threadKeys {
		if k == key {
			return true
		}
	}
	return false
}

// handleThreadsHello applies threads.v1 from client_hello: only the owner
// and enabled members (who may chat at all) keep a thread list; automation
// tokens never do. A capable connection is sent the snapshot at once.
func (g *Gateway) handleThreadsHello(client *Client, declared bool) {
	p := client.TurnPrincipal()
	ok := declared && g.sessions != nil && (p.IsOwner() || p.IsMember() && g.memberRefusal(p) == nil)
	client.setThreadsCapable(ok)
	if !ok {
		return
	}
	svc := g.threadSvc()
	if svc == nil {
		client.setThreadsCapable(false)
		return
	}
	svc.active.Store(true)
	g.sendThreadSnapshot(client)
}

// anyThreadClient reports whether any threads.v1 connection is open.
func (g *Gateway) anyThreadClient() bool {
	if g.ws == nil {
		return false
	}
	g.ws.ClientMu.RLock()
	defer g.ws.ClientMu.RUnlock()
	for _, c := range g.ws.Clients {
		if c.ThreadsCapable() {
			return true
		}
	}
	return false
}

// threadClients returns principalID's open threads.v1 connections. A
// member who was disabled gets nothing from the moment the registry says
// so, before the connection is closed.
func (g *Gateway) threadClients(principalID string) []*Client {
	if g.ws == nil {
		return nil
	}
	p, err := principal.Parse(principalID)
	if err != nil || !(p.IsOwner() || p.IsMember()) {
		return nil
	}
	if p.IsMember() && g.memberRefusal(p) != nil {
		return nil
	}
	g.ws.ClientMu.RLock()
	defer g.ws.ClientMu.RUnlock()
	var out []*Client
	for _, c := range g.ws.Clients {
		if c.ThreadsCapable() && c.TurnPrincipal() == p && !c.Gone() {
			out = append(out, c)
		}
	}
	return out
}

func threadBase(t protocol.MessageType) protocol.BaseMessage {
	now := time.Now()
	return protocol.BaseMessage{Type: t, ID: fmt.Sprintf("th_%d", now.UnixNano()), Timestamp: now}
}

func rfc3339(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// threadInfo renders a thread for the wire. days is the principal's
// retention (used for archived threads only).
func (g *Gateway) threadInfo(t threads.Thread, days int) protocol.ThreadInfo {
	info := protocol.ThreadInfo{
		ID: t.ID, Main: t.Main, Title: t.Title, TitleAuto: t.TitleAuto, SessionKey: t.SessionKey,
		Position: t.Position, Keep: t.Keep, StopOnDisconnect: t.StopOnDisconnect, Epoch: t.Epoch,
		MessageCount: t.MessageCount, CreatedAt: rfc3339(t.CreatedAt), UpdatedAt: rfc3339(t.UpdatedAt),
		LastMessageAt: rfc3339(t.LastMessageAt),
	}
	if t.StopOnDisconnect {
		info.GraceSeconds = t.GraceSeconds
	}
	if t.Archived() {
		info.ArchivedAt = rfc3339(t.ArchivedAt)
		exp, state := threads.Expiry(t, days, time.Now())
		info.ExpiresAt, info.RetentionState = rfc3339(exp), state
	} else if g.ws != nil {
		info.Busy = g.turns().Busy(t.SessionKey)
	}
	return info
}

// principalRetention returns principalID's effective retention.
func (g *Gateway) principalRetention(ctx context.Context, principalID string) int {
	svc := g.threadsSvc
	chosen, err := svc.store.RetentionChoice(ctx, principalID)
	if err != nil {
		chosen = nil
	}
	return svc.retentionDays(principalID, chosen)
}

// sendThreadSnapshot sends the connection its principal's open threads,
// making Main first when the principal has none.
func (g *Gateway) sendThreadSnapshot(client *Client) {
	svc := g.threadSvc()
	if svc == nil || !client.ThreadsCapable() {
		return
	}
	ctx := context.Background()
	p := client.TurnPrincipal()
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if err := g.ensureMainLocked(ctx, client); err != nil {
		g.logger.Warn("threads: Main thread unavailable", "client_id", client.ID, "error", err)
	}
	list, rev, err := svc.store.Open(ctx, p.ID)
	if err != nil {
		g.logger.Warn("threads: list unavailable", "client_id", client.ID, "error", err)
		g.sendThreadError(client, "", "unavailable", "The thread list is unavailable")
		return
	}
	keys := make(map[string]string, len(list))
	infos := make([]protocol.ThreadInfo, 0, len(list))
	for _, t := range list {
		if t.SessionGone && !t.Main {
			continue // removed by the next reconcile; never shown
		}
		keys[t.ID] = t.SessionKey
		infos = append(infos, g.threadInfo(t, 0))
	}
	client.setThreadKeys(keys)
	g.sendToClient(client, &protocol.ThreadOp{
		BaseMessage: threadBase(protocol.TypeThreadOp),
		Op:          protocol.ThreadOpSnapshot, Rev: rev, Threads: infos, MaxOpen: threads.MaxOpen,
	})
}

// handleThreadSync answers thread_sync with a snapshot.
func (g *Gateway) handleThreadSync(client *Client, _ *protocol.ThreadSync) {
	if !client.ThreadsCapable() {
		g.sendThreadError(client, "", "forbidden", "This connection does not keep threads (declare threads.v1)")
		return
	}
	g.reconcileThreadOrphans(context.Background())
	g.sendThreadSnapshot(client)
}

// deliverThreadOpLocked sends op to every threads.v1 connection of
// principalID and keeps their thread watch sets in step. svc.mu is held.
func (g *Gateway) deliverThreadOpLocked(principalID string, op *protocol.ThreadOp) {
	g.deliverThreadOpExceptLocked(principalID, op, nil)
}

// deliverThreadOpExceptLocked is deliverThreadOpLocked skipping except.
func (g *Gateway) deliverThreadOpExceptLocked(principalID string, op *protocol.ThreadOp, except *Client) {
	if op.Type == "" {
		op.BaseMessage = threadBase(protocol.TypeThreadOp)
	}
	for _, c := range g.threadClients(principalID) {
		if c == except {
			continue
		}
		switch op.Op {
		case protocol.ThreadOpPut:
			if op.Thread.ArchivedAt != "" {
				c.putThreadKey(op.Thread.ID, "")
			} else {
				c.putThreadKey(op.Thread.ID, op.Thread.SessionKey)
			}
		case protocol.ThreadOpRemove:
			c.putThreadKey(op.ID, "")
		}
		g.sendToClient(c, op)
	}
}

// deliverThreadPutLocked sends a thread.put of t at rev. An archived
// thread is sent as thread.remove (reason "archived"): the open list is
// what the ops describe; archived threads are read with thread_archived.
func (g *Gateway) deliverThreadPutLocked(t threads.Thread, rev int64) {
	if t.Archived() {
		g.deliverThreadOpLocked(t.Principal, &protocol.ThreadOp{Op: protocol.ThreadOpRemove, Rev: rev, ID: t.ID, Reason: "archived"})
		return
	}
	info := g.threadInfo(t, 0)
	g.deliverThreadOpLocked(t.Principal, &protocol.ThreadOp{Op: protocol.ThreadOpPut, Rev: rev, Thread: &info})
}

// sendThreadError answers a thread frame with an error_response.
func (g *Gateway) sendThreadError(client *Client, requestID, code, message string) {
	g.sendToClient(client, &protocol.ErrorResponse{
		BaseMessage: protocol.BaseMessage{
			Type: protocol.TypeErrorResponse, ID: fmt.Sprintf("err_%d", time.Now().UnixNano()), Timestamp: time.Now(),
		},
		Code: code, Message: message, RequestID: requestID,
	})
}

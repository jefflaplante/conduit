package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/threads"
)

// threads.v1 connections: capability, delivery, encoding and snapshots.
//
// What a threads.v1 connection receives for a thread it has NOT opened
// (with session_switch switch/watch or a chat_message): thread_op frames
// only (put, remove, order, busy). Session info, canvas ops and stream
// frames still follow the sessions the connection opened itself (Watches),
// exactly as for any client; the live mirror is Phase 3.

// ThreadsCapable reports whether the connection is synced: it declared
// threads.v1, may keep threads and was sent its first snapshot.
func (c *Client) ThreadsCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.threads
}

// threadsPermitted reports whether the connection declared threads.v1 and
// may keep threads (synced or about to be).
func (c *Client) threadsPermitted() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.threadsAllowed
}

func (c *Client) setThreadsAllowed(v bool) {
	c.mu.Lock()
	c.threadsAllowed = v
	if !v {
		c.threads = false
	}
	c.mu.Unlock()
}

// markThreadsSynced is set under the service lock right after the first
// snapshot is queued, so no thread op or busy frame can precede it.
func (c *Client) markThreadsSynced() {
	c.mu.Lock()
	c.threads = c.threadsAllowed
	c.mu.Unlock()
}

// threadsAllowedFor reports whether principal p may keep threads now: the
// owner, or a member the registry lets act.
func (g *Gateway) threadsAllowedFor(p principal.Principal) bool {
	return p.IsOwner() || p.IsMember() && g.memberRefusal(p) == nil
}

// handleThreadsHello applies threads.v1 from client_hello. Automation
// tokens never keep threads. A permitted connection is sent the snapshot
// at once.
func (g *Gateway) handleThreadsHello(client *Client, declared bool) {
	ok := declared && g.sessions != nil && g.threadsAllowedFor(client.TurnPrincipal())
	client.setThreadsAllowed(ok)
	if !ok {
		return
	}
	svc := g.threadSvc()
	if svc == nil {
		client.setThreadsAllowed(false)
		return
	}
	g.activateThreads(svc)
	g.sendThreadSnapshot(client)
}

// threadGate checks that a thread frame may be handled: the connection
// keeps threads and, for a member, the member may act now. It answers the
// refusal itself.
func (g *Gateway) threadGate(client *Client, requestID string) bool {
	if !client.threadsPermitted() {
		g.sendThreadError(client, requestID, "forbidden", "This connection does not keep threads (declare threads.v1)")
		return false
	}
	if p := client.TurnPrincipal(); p.IsMember() && g.memberRefusal(p) != nil {
		g.sendThreadError(client, requestID, "not_allowed", "Threads are not available to this person now")
		return false
	}
	return true
}

// anyThreadClient reports whether any synced threads.v1 connection is open.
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

// threadClients returns principalID's synced threads.v1 connections. A
// member who was disabled gets nothing from the moment the registry says
// so, before the connection is closed.
func (g *Gateway) threadClients(principalID string) []*Client {
	if g.ws == nil {
		return nil
	}
	p, err := principal.Parse(principalID)
	if err != nil || !g.threadsAllowedFor(p) {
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

// encodeThreadFrame encodes a thread frame with HTML escaping off (only
// the thread frames: every other frame keeps json.Marshal's bytes), which
// is what the page budgets measure.
func encodeThreadFrame(v interface{}) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// sendThreadFrame queues a thread frame. Nothing over threads.MaxFrameBytes
// is ever written: such a frame is a bug in a budget, so it is logged and
// the client gets an unavailable error instead. Otherwise the frame is
// queued like sendToClient queues a non-delta frame.
func (g *Gateway) sendThreadFrame(client *Client, v interface{}, requestID string) {
	data, err := encodeThreadFrame(v)
	if err != nil {
		g.logger.Error("threads: frame not encoded", "client_id", client.ID, "error", err)
		return
	}
	if len(data) > threads.MaxFrameBytes {
		g.logger.Error("threads: frame over the size limit was not sent", "client_id", client.ID,
			"bytes", len(data), "limit", threads.MaxFrameBytes)
		g.sendThreadError(client, requestID, "unavailable", "The answer is too large")
		return
	}
	select {
	case client.Send <- data:
	default:
		g.dropSlowClient(client)
	}
}

// threadInfo renders a thread for the wire. days is the principal's
// retention (used for archived threads only).
func (g *Gateway) threadInfo(t threads.Thread, days int) protocol.ThreadInfo {
	info := protocol.ThreadInfo{
		ID: t.ID, Main: t.Main, Title: t.Title, TitleAuto: t.TitleAuto, SessionKey: t.SessionKey,
		Position: t.Position, Keep: t.Keep, StopOnDisconnect: t.StopOnDisconnect, Epoch: t.Epoch,
		MessageCount: t.MessageCount, CreatedAt: rfc3339(t.CreatedAt), UpdatedAt: rfc3339(t.UpdatedAt),
		LastActivityAt: rfc3339(t.LastActivityAt),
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

// sendThreadSnapshot sends the connection its principal's open threads
// (choosing Main first when the principal has none) and marks the
// connection synced, all under the service lock.
func (g *Gateway) sendThreadSnapshot(client *Client) {
	svc := g.threadSvc()
	if svc == nil || !client.threadsPermitted() {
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
	infos := make([]protocol.ThreadInfo, 0, len(list))
	for _, t := range list {
		if t.SessionGone && !t.Main {
			continue // removed by the next reconcile; never shown
		}
		infos = append(infos, g.threadInfo(t, 0))
	}
	g.sendThreadFrame(client, &protocol.ThreadSnapshot{
		BaseMessage: threadBase(protocol.TypeThreadOp),
		Op:          protocol.ThreadOpSnapshot, Rev: rev, Threads: infos, MaxOpen: threads.MaxOpen,
	}, "")
	client.markThreadsSynced()
}

// handleThreadSync answers thread_sync with a snapshot.
func (g *Gateway) handleThreadSync(client *Client, _ *protocol.ThreadSync) {
	if !g.threadGate(client, "") {
		return
	}
	g.reconcileThreadOrphans(context.Background())
	g.sendThreadSnapshot(client)
}

// deliverThreadOpLocked sends op to every synced threads.v1 connection of
// principalID. svc.mu is held.
func (g *Gateway) deliverThreadOpLocked(principalID string, op *protocol.ThreadOp) {
	g.deliverThreadOpExceptLocked(principalID, op, nil)
}

// deliverThreadOpExceptLocked is deliverThreadOpLocked skipping except.
// Every list change goes through here, so it also refreshes the in-memory
// session index.
func (g *Gateway) deliverThreadOpExceptLocked(principalID string, op *protocol.ThreadOp, except *Client) {
	g.threadsSvc.reloadIndex(g)
	if op.Type == "" {
		op.BaseMessage = threadBase(protocol.TypeThreadOp)
	}
	for _, c := range g.threadClients(principalID) {
		if c == except {
			continue
		}
		g.sendThreadFrame(c, op, "")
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

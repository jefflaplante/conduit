package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"conduit/internal/monitoring"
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

// threadsOffered reports whether a client_hello declaring threads.v1 from
// this connection would be honoured: the gateway keeps sessions and the
// principal may keep threads. Automation tokens never may. gateway_info's
// supports (gatewayInfo) and the hello both ask this, so they agree.
func (g *Gateway) threadsOffered(client *Client) bool {
	return g.sessions != nil && g.threadsAllowedFor(client.TurnPrincipal())
}

// handleThreadsHello applies threads.v1 from client_hello. A permitted
// connection is sent the snapshot at once.
func (g *Gateway) handleThreadsHello(client *Client, declared bool) {
	ok := declared && g.threadsOffered(client)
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
//
// It returns the encoded size of the frame it queued, 0 when none was.
func (g *Gateway) sendThreadFrame(client *Client, v interface{}, requestID string) int {
	data, err := encodeThreadFrame(v)
	if err != nil {
		g.logger.Error("threads: frame not encoded", "client_id", client.ID, "error", err)
		return 0
	}
	if len(data) > threads.MaxFrameBytes {
		g.logger.Error("threads: frame over the size limit was not sent", "client_id", client.ID,
			"bytes", len(data), "limit", threads.MaxFrameBytes)
		g.sendThreadError(client, requestID, "unavailable", "The answer is too large")
		return 0
	}
	if !queueFrame(client, frameTypeIndex(v), data) {
		g.dropSlowClient(client)
		return 0
	}
	return len(data)
}

// threadInfo renders a thread for the wire. days is the principal's
// retention (used for archived threads only).
func (g *Gateway) threadInfo(t threads.Thread, days int) protocol.ThreadInfo {
	info := protocol.ThreadInfo{
		ID: t.ID, Main: t.Main, Title: t.Title, TitleAuto: t.TitleAuto, SessionKey: t.SessionKey,
		Position: t.Position, Keep: t.Keep, StopOnDisconnect: t.StopOnDisconnect, Epoch: t.Epoch,
		MessageCount: t.MessageCount, LastMessageID: t.LastMessageID,
		CreatedAt: rfc3339(t.CreatedAt), UpdatedAt: rfc3339(t.UpdatedAt),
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
		info.Busy = g.sessionBusy(t.SessionKey)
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
// and marks the connection synced, all under the service lock. A snapshot
// always holds Main: Main is chosen or repaired first, and a list without
// it counts as a failure. A failed build is tried once more; if that fails
// too the connection gets the unavailable op (no rev) instead and stays
// unsynced, so no other thread op reaches it before a good snapshot.
func (g *Gateway) sendThreadSnapshot(client *Client) {
	svc := g.threadSvc()
	if svc == nil || !client.threadsPermitted() {
		return
	}
	ctx := context.Background()
	svc.mu.Lock()
	defer svc.mu.Unlock()
	var (
		snap *protocol.ThreadSnapshot
		err  error
	)
	perf := monitoring.Perf()
	for attempt := 1; attempt <= threadSnapshotAttempts; attempt++ {
		buildStart := time.Now()
		if err = g.prepareThreadSnapshotLocked(ctx, client, attempt); err == nil {
			// Read, queued and marked synced with busyMu held: a
			// thread.busy read after this snapshot reaches the
			// connection after it, and none read before it does.
			err = func() error {
				svc.busyMu.Lock()
				defer svc.busyMu.Unlock()
				readCtx, cancel := context.WithTimeout(ctx, threadBusyReadTimeout)
				defer cancel()
				var readErr error
				if snap, readErr = g.readThreadSnapshotLocked(readCtx, client); readErr != nil {
					return readErr
				}
				perf.ThreadSnapshotBuild.At(monitoring.OutcomeOK).ObserveSince(buildStart)
				perf.ThreadSnapshotThreads.Observe(int64(len(snap.Threads)))
				g.sendThreadFrame(client, snap, "")
				client.markThreadsSynced()
				return nil
			}()
			if err == nil {
				return
			}
		}
		perf.ThreadSnapshotBuild.At(monitoring.OutcomeError).ObserveSince(buildStart)
		g.logger.Warn("threads: snapshot not built", "client_id", client.ID, "attempt", attempt, "error", err)
	}
	g.sendThreadFrame(client, &protocol.ThreadOp{
		BaseMessage: threadBase(protocol.TypeThreadOp),
		Op:          protocol.ThreadOpUnavailable, RetryAfterMs: threadRetryAfterMs,
	}, "")
}

// threadSnapshotAttempts is how many times a snapshot is built before the
// client is told to retry; threadRetryAfterMs is what it is told.
const (
	threadSnapshotAttempts = 2
	threadRetryAfterMs     = 2000
)

// threadSnapshotFault, when set (tests only), fails snapshot builds:
// attempt counts from 1 for each snapshot.
var threadSnapshotFault func(attempt int) error

// errNoMain is a snapshot build that found no Main after repairing it.
var errNoMain = errors.New("the thread list has no Main thread")

// prepareThreadSnapshotLocked chooses or repairs Main (which may send a
// thread.put, so busyMu is not held yet). svc.mu is held.
func (g *Gateway) prepareThreadSnapshotLocked(ctx context.Context, client *Client, attempt int) error {
	if threadSnapshotFault != nil {
		if err := threadSnapshotFault(attempt); err != nil {
			return err
		}
	}
	if err := g.ensureMainLocked(ctx, client); err != nil {
		return fmt.Errorf("main: %w", err)
	}
	return nil
}

// readThreadSnapshotLocked reads the open list. svc.mu and busyMu are
// held.
func (g *Gateway) readThreadSnapshotLocked(ctx context.Context, client *Client) (*protocol.ThreadSnapshot, error) {
	list, rev, err := g.threadsSvc.store.Open(ctx, client.TurnPrincipal().ID)
	if err != nil {
		return nil, err
	}
	infos := make([]protocol.ThreadInfo, 0, len(list))
	hasMain := false
	for _, t := range list {
		if t.SessionGone && !t.Main {
			continue // removed by the next reconcile; never shown
		}
		hasMain = hasMain || t.Main
		infos = append(infos, g.threadInfo(t, 0))
	}
	if !hasMain {
		return nil, errNoMain
	}
	return &protocol.ThreadSnapshot{
		BaseMessage: threadBase(protocol.TypeThreadOp),
		Op:          protocol.ThreadOpSnapshot, Rev: rev, Threads: infos, MaxOpen: threads.MaxOpen,
	}, nil
}

// handleThreadSync answers thread_sync with a snapshot.
func (g *Gateway) handleThreadSync(client *Client, _ *protocol.ThreadSync) {
	if !g.threadGate(client, "") {
		return
	}
	g.reconcileThreadOrphans(context.Background())
	g.sendThreadSnapshot(client)
}

// threadCause is what caused a list change: the thread_update's request
// id and the client name of the connection that sent it (or that sent the
// /topic or /home moving Main). Zero for other causes.
type threadCause struct {
	requestID string
	by        string
}

// updateCause is the cause of client's thread_update msg.
func updateCause(client *Client, msg *protocol.ThreadUpdate) threadCause {
	return threadCause{requestID: msg.RequestID, by: client.ClientName()}
}

func (c threadCause) stamp(op *protocol.ThreadOp) *protocol.ThreadOp {
	op.RequestID, op.By = c.requestID, c.by
	return op
}

type threadCauseKey struct{}

// withThreadCause marks ctx as acting for the connection named by (a
// command from it), so a Main move it causes says so.
func withThreadCause(ctx context.Context, by string) context.Context {
	return context.WithValue(ctx, threadCauseKey{}, threadCause{by: by})
}

func threadCauseFrom(ctx context.Context) threadCause {
	c, _ := ctx.Value(threadCauseKey{}).(threadCause)
	return c
}

// deliverThreadOpLocked sends op to every synced threads.v1 connection of
// principalID, the one that caused it included. Every list change goes
// through here, so it also refreshes the in-memory session index. svc.mu
// is held.
func (g *Gateway) deliverThreadOpLocked(principalID string, op *protocol.ThreadOp) {
	g.threadsSvc.reloadIndex(g)
	if op.Type == "" {
		op.BaseMessage = threadBase(protocol.TypeThreadOp)
	}
	for _, c := range g.threadClients(principalID) {
		g.sendThreadFrame(c, op, "")
	}
}

// deliverThreadPutLocked sends a thread.put of t at rev with no cause.
func (g *Gateway) deliverThreadPutLocked(t threads.Thread, rev int64) {
	g.deliverThreadPutByLocked(t, rev, threadCause{})
}

// deliverThreadPutByLocked sends a thread.put of t at rev, stamped with
// cause. An archived thread is sent as thread.remove (reason "archived"):
// the open list is what the ops describe; archived threads are read with
// thread_archived.
func (g *Gateway) deliverThreadPutByLocked(t threads.Thread, rev int64, cause threadCause) {
	if t.Archived() {
		g.deliverThreadOpLocked(t.Principal, cause.stamp(&protocol.ThreadOp{Op: protocol.ThreadOpRemove, Rev: rev, ID: t.ID, Reason: "archived"}))
		return
	}
	// What the session holds is read again with busyMu held, and the put
	// is queued before it is released, so the put never names an older
	// count or last message than a thread.busy sent before it (t was read
	// when the list changed, outside busyMu).
	svc := g.threadsSvc
	svc.busyMu.Lock()
	defer svc.busyMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), threadBusyReadTimeout)
	defer cancel()
	if cur, err := svc.store.Get(ctx, t.Principal, t.ID); err != nil {
		// The put still goes out, with what t held when the list changed.
		g.logger.Warn("threads: put sent without a fresh read", "thread_id", t.ID, "error", err)
	} else if cur.SessionKey == t.SessionKey {
		t.MessageCount, t.LastMessageID, t.LastActivityAt = cur.MessageCount, cur.LastMessageID, cur.LastActivityAt
	}
	info := g.threadInfo(t, 0)
	g.deliverThreadOpLocked(t.Principal, cause.stamp(&protocol.ThreadOp{Op: protocol.ThreadOpPut, Rev: rev, Thread: &info}))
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

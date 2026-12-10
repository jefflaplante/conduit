package gateway

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/threads"
)

// Thread sync for rich clients (docs/rich-client.md, "Threads"): the
// gateway keeps each principal's thread list (internal/threads, migration
// 22) and sends every change to all of that principal's connections that
// declared threads.v1.
//
// Cost when no client uses it: nothing is written and the hooks below stop
// at one atomic load (active) until a thread row exists or a threads.v1
// client says hello. Once threads exist, a turn costs, per start and end, a
// scan of the connection map and, only when a threads.v1 connection of any
// principal is open, one indexed SELECT of the thread by session key and a
// thread.busy frame to that principal's connections; a chat from a
// threads.v1 connection costs two indexed SELECTs (Main and archived
// checks) plus a session read when it is sent in Main; a /reset or
// compaction of a thread's session one UPDATE.

// threadRetentionInterval is how often archived threads are checked
// against their retention.
const threadRetentionInterval = 24 * time.Hour

type threadsService struct {
	store  *threads.Store
	active atomic.Bool
	// mu serializes list changes with their delivery, so every connection
	// sees revisions in order and a snapshot is never older than an op
	// already sent.
	mu sync.Mutex
	// busyMu orders thread.busy frames: whoever sends last read the
	// latest state.
	busyMu sync.Mutex
	policy threads.RetentionPolicy
}

// threadSvc returns the thread service, or nil when the gateway has no
// session store.
func (g *Gateway) threadSvc() *threadsService {
	g.threadsOnce.Do(func() {
		if g.sessions == nil {
			return
		}
		svc := &threadsService{store: threads.NewStore(g.sessions.DB())}
		if g.config != nil {
			svc.policy = threads.RetentionPolicy{
				DefaultDays:   g.config.Threads.EffectiveArchiveRetentionDays(),
				MemberMaxDays: g.config.Threads.MemberMaxRetentionDays,
			}
		} else {
			svc.policy = threads.RetentionPolicy{DefaultDays: threads.DefaultRetentionDays}
		}
		if exists, err := svc.store.Any(context.Background()); err == nil && exists {
			svc.active.Store(true)
		}
		g.sessions.SetTranscriptResetHook(g.threadTranscriptReset)
		g.threadsSvc = svc
	})
	return g.threadsSvc
}

// threadsActive returns the service when threads are in use.
func (g *Gateway) threadsActive() *threadsService {
	svc := g.threadSvc()
	if svc == nil || !svc.active.Load() {
		return nil
	}
	return svc
}

// retentionDays is the archive retention that applies to principalID.
func (svc *threadsService) retentionDays(principalID string, chosen *int) int {
	p, _ := principal.Parse(principalID)
	return svc.policy.Effective(p.IsMember(), chosen)
}

// startThreads runs at gateway start: restores the stop-on-disconnect
// policies saved on thread rows, drops rows whose session is gone, and
// checks retention now and daily.
func (g *Gateway) startThreads(ctx context.Context) {
	svc := g.threadSvc()
	if svc == nil {
		return
	}
	if svc.active.Load() {
		g.restoreThreadPolicies(ctx)
		g.reconcileThreadOrphans(ctx)
		g.threadRetentionRun(ctx)
	}
	go func() {
		ticker := time.NewTicker(threadRetentionInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if g.threadsActive() != nil {
					g.reconcileThreadOrphans(ctx)
					g.threadRetentionRun(ctx)
				}
			}
		}
	}()
}

// restoreThreadPolicies puts the saved stop-on-disconnect policies back in
// memory (they used to be lost on restart).
func (g *Gateway) restoreThreadPolicies(ctx context.Context) {
	if g.ws == nil {
		return
	}
	list, err := g.threadsSvc.store.WithPolicy(ctx)
	if err != nil {
		g.logger.Warn("threads: stop-on-disconnect policies not restored", "error", err)
		return
	}
	for _, t := range list {
		g.ws.disconnect.set(t.SessionKey, true, t.GraceSeconds)
	}
}

// reconcileThreadOrphans removes rows whose session was deleted elsewhere
// (a member purge, a maintenance prune of a topic session), so a row and
// its session cannot stay apart; Main is re-resolved instead.
func (g *Gateway) reconcileThreadOrphans(ctx context.Context) {
	svc := g.threadsSvc
	list, err := svc.store.Orphans(ctx)
	if err != nil {
		g.logger.Warn("threads: orphan check failed", "error", err)
		return
	}
	for _, t := range list {
		if t.Main {
			g.refreshMain(ctx, t)
			continue
		}
		g.removeOrphanThread(ctx, t)
	}
}

// removeOrphanThread deletes the row of a thread whose session is gone and
// tells the principal's connections.
func (g *Gateway) removeOrphanThread(ctx context.Context, t threads.Thread) {
	svc := g.threadsSvc
	svc.mu.Lock()
	defer svc.mu.Unlock()
	rev, err := svc.store.Remove(ctx, t.Principal, t.ID)
	if err != nil {
		g.logger.Warn("threads: orphan not removed", "thread", t.ID, "error", err)
		return
	}
	g.logger.Info("threads: removed a thread whose session is gone", "thread", t.ID, "principal", t.Principal)
	g.deliverThreadOpLocked(t.Principal, &protocol.ThreadOp{Op: protocol.ThreadOpRemove, Rev: rev, ID: t.ID, Reason: "deleted"})
}

// threadPrunable says whether a due thread may be deleted now and why not.
// Deletion needs a memo of the thread first (owner decision 8), which this
// gateway does not write yet: every due thread waits for its summary.
// The turn and approval checks stay first so a memo can never be taken of
// a thread that is still changing.
func (g *Gateway) threadPrunable(t threads.Thread) (bool, string) {
	if g.ws != nil && g.turns().Busy(t.SessionKey) {
		return false, "running"
	}
	if g.approvals != nil && len(g.approvals.Pending(t.SessionKey)) > 0 {
		return false, "approval_pending"
	}
	return false, threads.StateWaiting
}

// threadRetentionRun checks archived threads against their retention. It
// deletes nothing while memos do not exist; it logs how many threads are
// due (ids only, at debug).
func (g *Gateway) threadRetentionRun(ctx context.Context) {
	svc := g.threadsSvc
	plan, err := svc.store.RetentionPlan(ctx, time.Now(), svc.retentionDays)
	if err != nil {
		g.logger.Warn("threads: retention check failed", "error", err)
		return
	}
	counts := map[string]int{}
	for _, c := range plan {
		_, why := g.threadPrunable(c.Thread)
		counts[why]++
		g.logger.Debug("threads: archived thread past retention kept", "thread", c.Thread.ID,
			"principal", c.Thread.Principal, "reason", why)
	}
	if len(plan) > 0 {
		g.logger.Info("threads: archived threads past retention are kept until their summary exists",
			"due", len(plan), "waiting_for_summary", counts[threads.StateWaiting],
			"running", counts["running"], "approval_pending", counts["approval_pending"])
	}
}

// threadBusyChanged is the turn runner's start/end hook: it sends
// thread.busy to the thread's principal's connections.
func (g *Gateway) threadBusyChanged(sessionKey string) {
	svc := g.threadsActive()
	if svc == nil || !g.anyThreadClient() {
		return
	}
	t, err := svc.store.BySession(context.Background(), sessionKey)
	if err != nil || t.Archived() {
		return
	}
	targets := g.threadClients(t.Principal)
	if len(targets) == 0 {
		return
	}
	svc.busyMu.Lock()
	defer svc.busyMu.Unlock()
	busy := g.turns().Busy(sessionKey)
	count := t.MessageCount
	op := &protocol.ThreadOp{
		BaseMessage: threadBase(protocol.TypeThreadOp),
		Op:          protocol.ThreadOpBusy, ID: t.ID, Busy: &busy, MessageCount: &count,
		LastMessageAt: rfc3339(t.LastMessageAt),
	}
	for _, c := range targets {
		g.sendToClient(c, op)
	}
}

// threadTranscriptReset is the session store's clear/compaction hook: the
// thread's transcript epoch moves on and every device is told, so a client
// paging the old transcript resets.
func (g *Gateway) threadTranscriptReset(sessionKey string) {
	svc := g.threadsActive()
	if svc == nil {
		return
	}
	svc.mu.Lock()
	defer svc.mu.Unlock()
	t, rev, found, err := svc.store.BumpEpoch(context.Background(), sessionKey)
	if err != nil {
		g.logger.Warn("threads: transcript epoch not advanced", "session_key", sessionKey, "error", err)
		return
	}
	if !found {
		return
	}
	g.deliverThreadPutLocked(t, rev)
}

// threadArchivedSession reports whether sessionKey is an archived thread of
// p (chat into it from a threads.v1 connection is refused: archived threads
// are read-only).
func (g *Gateway) threadArchivedSession(p principal.Principal, sessionKey string) bool {
	svc := g.threadsActive()
	if svc == nil {
		return false
	}
	t, err := svc.store.BySession(context.Background(), sessionKey)
	return err == nil && t.Principal == p.ID && t.Archived()
}

// persistThreadPolicy saves a stop-on-disconnect policy set through
// session_switch on the thread row of that session, if it has one, so it
// survives a restart and every device sees it.
func (g *Gateway) persistThreadPolicy(sessionKey string, on bool, graceSeconds int) {
	svc := g.threadsActive()
	if svc == nil {
		return
	}
	ctx := context.Background()
	t, err := svc.store.BySession(ctx, sessionKey)
	if err != nil {
		return
	}
	if graceSeconds > int(maxDisconnectGrace/time.Second) {
		graceSeconds = int(maxDisconnectGrace / time.Second)
	}
	svc.mu.Lock()
	defer svc.mu.Unlock()
	t, rev, changed, err := svc.store.SetPolicy(ctx, t.Principal, t.ID, on, graceSeconds)
	if err != nil {
		g.logger.Warn("threads: policy not saved", "thread", t.ID, "error", err)
		return
	}
	if changed {
		g.deliverThreadPutLocked(t, rev)
	}
}

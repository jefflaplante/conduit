package gateway

import (
	"context"
	"errors"
	"fmt"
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
// Cost. Until a thread row exists or a threads.v1 client says hello,
// nothing is written and every hook stops at one atomic load (active).
// After that, which sessions are threads is kept in memory (index,
// reloaded after every list change), so:
//   - a turn of a session that is not a thread costs one map lookup at its
//     start, end and gate;
//   - a turn of a thread costs, at start and end, one indexed SELECT (the
//     thread with its session's count and activity) and a thread.busy
//     frame, only while a threads.v1 connection of any principal is open;
//   - a chat from a threads.v1 connection costs map lookups, plus one
//     indexed SELECT and a session read when it is sent in Main;
//   - a /reset or compaction of a thread's session costs one UPDATE.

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

	idxMu sync.RWMutex
	index map[string]threads.Ref // session key -> thread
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
		g.threadsSvc = svc
		if exists, err := svc.store.Any(context.Background()); err == nil && exists {
			g.activateThreads(svc)
		}
		g.sessions.SetTranscriptResetHook(g.threadTranscriptReset)
	})
	return g.threadsSvc
}

// activateThreads turns the hooks on and loads the session index.
func (g *Gateway) activateThreads(svc *threadsService) {
	if svc.active.Swap(true) {
		return
	}
	svc.reloadIndex(g)
}

// reloadIndex reads which sessions are threads. Called after every list
// change (deliverThreadOpExceptLocked) and on activation.
func (svc *threadsService) reloadIndex(g *Gateway) {
	idx, err := svc.store.Index(context.Background())
	if err != nil {
		g.logger.Warn("threads: session index not loaded", "error", err)
		return
	}
	svc.idxMu.Lock()
	svc.index = idx
	svc.idxMu.Unlock()
}

// ref returns the thread on sessionKey from the in-memory index.
func (svc *threadsService) ref(sessionKey string) (threads.Ref, bool) {
	svc.idxMu.RLock()
	defer svc.idxMu.RUnlock()
	r, ok := svc.index[sessionKey]
	return r, ok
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
// tells the principal's connections (thread.remove, reason "deleted").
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
// thread.busy to the thread's principal's connections. A session that is
// not a thread costs one map lookup. It never panics into the turn.
func (g *Gateway) threadBusyChanged(sessionKey string) {
	defer func() {
		if p := recover(); p != nil {
			g.logger.Error("threads: busy hook panicked", "panic", fmt.Sprint(p))
		}
	}()
	svc := g.threadsActive()
	if svc == nil {
		return
	}
	ref, ok := svc.ref(sessionKey)
	if !ok || ref.Archived || !g.anyThreadClient() {
		return
	}
	targets := g.threadClients(ref.Principal)
	if len(targets) == 0 {
		return
	}
	t, err := svc.store.BySession(context.Background(), sessionKey)
	if err != nil || t.Archived() {
		return
	}
	svc.busyMu.Lock()
	defer svc.busyMu.Unlock()
	busy := g.turns().Busy(sessionKey)
	count := t.MessageCount
	op := &protocol.ThreadOp{
		BaseMessage: threadBase(protocol.TypeThreadOp),
		Op:          protocol.ThreadOpBusy, ID: t.ID, Busy: &busy, MessageCount: &count,
		LastActivityAt: rfc3339(t.LastActivityAt),
	}
	for _, c := range targets {
		g.sendThreadFrame(c, op, "")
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
	if _, ok := svc.ref(sessionKey); !ok {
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

// threadArchivedSession reports whether sessionKey is an archived thread
// (of any principal).
func (g *Gateway) threadArchivedSession(sessionKey string) bool {
	svc := g.threadsActive()
	if svc == nil {
		return false
	}
	r, ok := svc.ref(sessionKey)
	return ok && r.Archived
}

// errArchivedFull is the turn error when an archived thread cannot be
// brought back because the open list is full.
var errArchivedFull = fmt.Errorf("this conversation is archived and %d threads are open; archive one in the app first", threads.MaxOpen)

// threadTurnGate is the turn runner's gate: nothing is ever written to an
// archived thread's session. A threads.v1 connection is refused before it
// gets here (ws_chat.go); any other turn (an older app, the TUI, a wake)
// unarchives the thread first, which every device is told of, or fails
// when the open list is full.
func (g *Gateway) threadTurnGate(sessionKey string) error {
	if !g.threadArchivedSession(sessionKey) {
		return nil
	}
	svc := g.threadsSvc
	ref, _ := svc.ref(sessionKey)
	svc.mu.Lock()
	defer svc.mu.Unlock()
	t, rev, changed, err := svc.store.Unarchive(context.Background(), ref.Principal, ref.ID)
	switch {
	case errors.Is(err, threads.ErrLimit):
		return errArchivedFull
	case err != nil:
		g.logger.Warn("threads: archived thread not unarchived for a turn", "thread", ref.ID, "error", err)
		return errors.New("this conversation is archived and could not be reopened")
	}
	if changed {
		g.logger.Info("threads: archived thread reopened by a turn", "thread", ref.ID, "principal", ref.Principal)
		g.deliverThreadPutLocked(t, rev)
	}
	return nil
}

// persistThreadPolicy saves a stop-on-disconnect policy set through
// session_switch on the thread row of that session, if it has one, so it
// survives a restart and every device sees it.
func (g *Gateway) persistThreadPolicy(sessionKey string, on bool, graceSeconds int) {
	svc := g.threadsActive()
	if svc == nil {
		return
	}
	if _, ok := svc.ref(sessionKey); !ok {
		return
	}
	ctx := context.Background()
	cur, err := svc.store.BySession(ctx, sessionKey) // the thread ON this session (not Main's home)
	if err != nil {
		return
	}
	svc.mu.Lock()
	defer svc.mu.Unlock()
	t, rev, changed, err := svc.store.SetPolicy(ctx, cur.Principal, cur.ID, on, graceSeconds)
	if err != nil {
		g.logger.Warn("threads: policy not saved", "thread", cur.ID, "error", err)
		return
	}
	if changed {
		g.deliverThreadPutLocked(t, rev)
	}
}

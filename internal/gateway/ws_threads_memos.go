package gateway

import (
	"context"
	"errors"
	"time"

	"conduit/internal/protocol"
	"conduit/internal/threads"
)

// thread_memos, thread_memo_get, thread_memo_delete: recall of archived
// threads after retention deleted them (owner decision 8). Every lookup is
// by (principal, memo id) in SQL, so another principal's memo is
// "not_found" exactly like an unknown one. Memo text is never logged.

// memoSnippetRunes bounds the summary excerpt in a memo list.
const memoSnippetRunes = 200

// memoInfo renders a memo for the wire; whole is the full summary
// (thread_memo_get), otherwise only a snippet.
func memoInfo(m threads.Memo, whole bool) protocol.ThreadMemoInfo {
	info := protocol.ThreadMemoInfo{
		ID: m.ID, ThreadID: m.ThreadID, Title: m.Title, State: m.State, MessageCount: m.MessageCount,
		Kind: m.Kind, Coverage: m.Coverage, ChunksRead: m.ChunksRead, CharsRead: m.CharsRead, TotalChars: m.TotalChars,
		Model: m.Model, ThreadCreatedAt: rfc3339(m.ThreadCreatedAt), ArchivedAt: rfc3339(m.ArchivedAt),
		DeletedAt: rfc3339(m.DeletedAt), CreatedAt: rfc3339(m.CreatedAt), UpdatedAt: rfc3339(m.UpdatedAt),
	}
	if m.State == threads.MemoWaiting || m.State == threads.MemoInProgress {
		info.Reason = m.Reason
		info.NextAttemptAt = rfc3339(m.NextAttempt)
		return info
	}
	if whole {
		info.Summary = m.Summary
	} else {
		info.Snippet, _ = threads.CutRunes(m.Summary, memoSnippetRunes)
	}
	return info
}

// handleThreadMemos answers a page of the principal's memos, or a search
// over their titles and summaries.
func (g *Gateway) handleThreadMemos(client *Client, msg *protocol.ThreadMemosRequest) {
	if !g.threadGate(client, msg.RequestID) {
		return
	}
	ctx := context.Background()
	store := g.threadSvc().store
	p := client.TurnPrincipal()
	out := &protocol.ThreadMemos{
		BaseMessage: threadBase(protocol.TypeThreadMemos),
		RequestID:   msg.RequestID, Memos: []protocol.ThreadMemoInfo{},
	}
	var list []threads.Memo
	var err error
	if msg.Query != "" {
		out.Query = msg.Query
		list, err = store.SearchMemos(ctx, p.ID, msg.Query, msg.Limit)
	} else {
		list, out.Next, err = store.Memos(ctx, p.ID, msg.Cursor, msg.Limit)
	}
	if err != nil {
		g.sendThreadError(client, msg.RequestID, threads.Code(err), "Memos are unavailable")
		return
	}
	for _, m := range list {
		out.Memos = append(out.Memos, memoInfo(m, false))
	}
	g.sendThreadFrame(client, out, msg.RequestID)
}

// handleThreadMemoGet answers one memo whole.
func (g *Gateway) handleThreadMemoGet(client *Client, msg *protocol.ThreadMemoGet) {
	if !g.threadGate(client, msg.RequestID) {
		return
	}
	if !threads.ValidMemoID(msg.MemoID) {
		g.sendThreadError(client, msg.RequestID, "invalid_request", "A valid memo_id is required")
		return
	}
	m, err := g.threadSvc().store.Memo(context.Background(), client.TurnPrincipal().ID, msg.MemoID)
	if err != nil {
		g.sendThreadError(client, msg.RequestID, threads.Code(err), "No such memo")
		return
	}
	info := memoInfo(m, true)
	for _, id := range m.MediaIDs {
		if g.readerMayFetchMedia(client.TurnPrincipal(), id) {
			info.MediaIDs = append(info.MediaIDs, id)
		}
	}
	g.sendThreadFrame(client, &protocol.ThreadMemoGet{
		BaseMessage: threadBase(protocol.TypeThreadMemoGet),
		RequestID:   msg.RequestID, MemoID: m.ID, Memo: &info,
	}, msg.RequestID)
}

// handleThreadMemoDelete deletes one of the principal's memos and its
// Brain copy. A memo of a thread that still exists only means retention
// writes a new one before that thread can be deleted.
func (g *Gateway) handleThreadMemoDelete(client *Client, msg *protocol.ThreadMemoDelete) {
	if !g.threadGate(client, msg.RequestID) {
		return
	}
	if !threads.ValidMemoID(msg.MemoID) {
		g.sendThreadError(client, msg.RequestID, "invalid_request", "A valid memo_id is required")
		return
	}
	ctx := context.Background()
	svc := g.threadSvc()
	// No lock with retention runs: a run re-reads the memo inside its
	// delete transaction, so a thread whose memo is gone is not deleted.
	p := client.TurnPrincipal()
	if m, err := svc.store.Memo(ctx, p.ID, msg.MemoID); err == nil && m.PurgePending {
		// Its search purge first (else the maintenance orphan sweep).
		if err := g.purgeThreadSearch(ctx, m.SessionKey); err != nil {
			g.logger.Warn("threads: search rows of a deleted thread not purged", "memo", m.ID, "error", err)
		}
	}
	m, err := svc.store.DeleteMemo(ctx, p.ID, msg.MemoID)
	if err != nil {
		if !errors.Is(err, threads.ErrNotFound) {
			g.logger.Warn("threads: memo not deleted", "memo", msg.MemoID, "error", err)
		}
		g.sendThreadError(client, msg.RequestID, threads.Code(err), "No such memo")
		return
	}
	g.deleteMemoBrain(ctx, m)
	g.logger.Info("threads: memo deleted", "memo", m.ID, "principal", m.Principal)
	g.auditThreadEvent(map[string]any{"event": "memo_deleted", "by": "client", "principal": m.Principal,
		"memo": m.ID, "thread": m.ThreadID})
	g.sendThreadFrame(client, &protocol.ThreadMemoDelete{
		BaseMessage: threadBase(protocol.TypeThreadMemoDelete),
		RequestID:   msg.RequestID, MemoID: m.ID, Deleted: true,
	}, msg.RequestID)
}

// withMemoStates adds each archived entry's memo id, state, coverage and
// reason, and when retention may delete it at the earliest.
func (g *Gateway) withMemoStates(ctx context.Context, principalID string, days int, entries []protocol.ThreadArchivedEntry, list []threads.Thread) {
	svc := g.threadSvc()
	store := svc.store
	now := time.Now()
	if trusted, _, _, _, err := store.ClockStatus(ctx); err == nil && !trusted.IsZero() {
		now = trusted
	}
	mode := g.threadDeletionMode()
	for i := range entries {
		if i < len(list) {
			entries[i].DeleteAfter = rfc3339(store.DeleteAfter(ctx, list[i], days, now, mode))
			if mode != threads.DeletionOn && entries[i].DeleteAfter != "" {
				entries[i].Deletion = mode
			}
		}
	}
	if len(entries) == 0 {
		return
	}
	keys := make([]string, 0, len(entries))
	for _, e := range entries {
		keys = append(keys, e.SessionKey)
	}
	states, err := g.threadSvc().store.MemoStates(ctx, principalID, keys)
	if err != nil {
		g.logger.Warn("threads: memo states unavailable", "error", err)
		return
	}
	for i := range entries {
		m, ok := states[entries[i].SessionKey]
		if !ok {
			continue
		}
		entries[i].MemoID, entries[i].MemoState, entries[i].MemoCoverage = m.ID, m.State, m.Coverage
		if m.State == threads.MemoWaiting || m.State == threads.MemoInProgress {
			entries[i].MemoReason = m.Reason
		}
	}
}

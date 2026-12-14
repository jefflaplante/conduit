package gateway

import (
	"context"
	"errors"
	"time"

	"conduit/internal/media"
	"conduit/internal/monitoring"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/threads"
)

// thread_history, thread_message_get, thread_archived, thread_settings
// (memo frames: ws_threads_memos.go).
// Every lookup is by (principal, thread id) in SQL, so an id of another
// principal is "not_found" exactly like an unknown one.

// threadForRead finds a thread of the connection's principal for reading
// (open or archived). It answers the error itself and returns ok false.
func (g *Gateway) threadForRead(ctx context.Context, client *Client, requestID, id string) (threads.Thread, bool) {
	// The gate re-checks a member's registry state on every read.
	if !g.threadGate(client, requestID) {
		return threads.Thread{}, false
	}
	if !threads.ValidID(id) {
		g.sendThreadError(client, requestID, "invalid_request", "A valid thread_id is required")
		return threads.Thread{}, false
	}
	p := client.TurnPrincipal()
	t, err := g.threadSvc().store.Get(ctx, p.ID, id)
	if err != nil {
		g.sendThreadError(client, requestID, threads.Code(err), threadErrorText(err))
		return t, false
	}
	if t.SessionGone {
		if t.Main {
			g.refreshMain(ctx, t)
		} else {
			g.removeOrphanThread(ctx, t)
		}
		g.sendThreadError(client, requestID, "not_found", "No such thread")
		return t, false
	}
	s, err := g.sessions.GetSession(t.SessionKey)
	if err != nil || !wsCanAccessSession(client, s) {
		g.sendThreadError(client, requestID, "not_found", "No such thread")
		return t, false
	}
	return t, true
}

// threadMessages renders messages for the reader: media ids are kept only
// when the reader may fetch them.
func (g *Gateway) threadMessages(p principal.Principal, msgs []threads.Message) []protocol.ThreadMessage {
	out := make([]protocol.ThreadMessage, 0, len(msgs))
	for _, m := range msgs {
		w := protocol.ThreadMessage{
			ID: m.ID, Role: m.Role, Content: m.Content, Timestamp: rfc3339(m.Timestamp), Kind: m.Kind,
			Truncated: m.Truncated, Length: m.Length, Offset: m.Offset,
		}
		for _, id := range m.Media {
			if g.readerMayFetchMedia(p, id) {
				w.Media = append(w.Media, protocol.ThreadMedia{ID: id})
			}
		}
		out = append(out, w)
	}
	return out
}

// readerMayFetchMedia applies the GET /api/media rules: the owner reads
// every stored image, a member only those recorded for them (or shared).
func (g *Gateway) readerMayFetchMedia(p principal.Principal, id string) bool {
	if !media.ValidID(id) {
		return false
	}
	if p.IsOwner() {
		return true
	}
	return g.memberMayReadMedia(p, id)
}

// handleThreadHistory answers a page of a thread's transcript. A cursor of
// an older epoch, or one whose anchor message is gone (compacted, reset),
// is answered with the newest page and reset true: the client replaces
// what it shows instead of merging.
func (g *Gateway) handleThreadHistory(client *Client, msg *protocol.ThreadHistoryRequest) {
	ctx := context.Background()
	if msg.Before != "" && msg.After != "" {
		g.sendThreadError(client, msg.RequestID, "invalid_request", "Give before or after, not both")
		return
	}
	t, ok := g.threadForRead(ctx, client, msg.RequestID, msg.ThreadID)
	if !ok {
		return
	}
	req := threads.PageRequest{Before: msg.Before, After: msg.After, Limit: msg.Limit, MaxBytes: msg.MaxBytes}
	reset := false
	if (req.Before != "" || req.After != "") && msg.Epoch != nil && *msg.Epoch != t.Epoch {
		reset, req.Before, req.After = true, "", ""
	}
	store := g.threadsSvc.store
	perf := monitoring.Perf()
	queryStart := time.Now()
	page, err := store.Page(ctx, t.SessionKey, req)
	if errors.Is(err, threads.ErrAnchorGone) {
		reset, req.Before, req.After = true, "", ""
		page, err = store.Page(ctx, t.SessionKey, req)
	}
	perf.ThreadHistoryQuery.At(monitoring.OutcomeOf(err)).ObserveSince(queryStart)
	if err != nil {
		g.logger.Warn("threads: history unavailable", "thread", t.ID, "error", err)
		g.sendThreadError(client, msg.RequestID, "unavailable", "History is unavailable")
		return
	}
	perf.ThreadHistoryRows.Observe(int64(len(page.Messages)))
	size := g.sendThreadFrame(client, &protocol.ThreadHistory{
		BaseMessage: threadBase(protocol.TypeThreadHistory),
		RequestID:   msg.RequestID, ThreadID: t.ID, SessionKey: t.SessionKey, Epoch: t.Epoch,
		Reset: reset, HasMore: page.More, Archived: t.Archived(), AfterCursor: page.AfterCursor,
		Messages: g.threadMessages(client.TurnPrincipal(), page.Messages),
	}, msg.RequestID)
	if size > 0 {
		perf.ThreadHistoryBytes.Observe(int64(size))
	}
}

// handleThreadMessageGet answers one message, or the range of it from
// offset that fits max_bytes encoded (at most 1 MiB).
func (g *Gateway) handleThreadMessageGet(client *Client, msg *protocol.ThreadMessageGet) {
	ctx := context.Background()
	t, ok := g.threadForRead(ctx, client, msg.RequestID, msg.ThreadID)
	if !ok {
		return
	}
	m, err := g.threadsSvc.store.Message(ctx, t.SessionKey, msg.MessageID, msg.Offset, msg.MaxBytes)
	if err != nil {
		code := threads.Code(err)
		if code == "unavailable" {
			g.logger.Warn("threads: message unavailable", "thread", t.ID, "error", err)
		}
		g.sendThreadError(client, msg.RequestID, code, "No such message")
		return
	}
	one := g.threadMessages(client.TurnPrincipal(), []threads.Message{m})[0]
	g.sendThreadFrame(client, &protocol.ThreadMessageGet{
		BaseMessage: threadBase(protocol.TypeThreadMessageGet),
		RequestID:   msg.RequestID, ThreadID: t.ID, MessageID: m.ID, Message: &one,
	}, msg.RequestID)
}

// handleThreadArchived answers a page of archived threads, or a search
// over their titles and messages (recall).
func (g *Gateway) handleThreadArchived(client *Client, msg *protocol.ThreadArchivedRequest) {
	if !g.threadGate(client, msg.RequestID) {
		return
	}
	ctx := context.Background()
	svc := g.threadSvc()
	p := client.TurnPrincipal()
	days := g.principalRetention(ctx, p.ID)
	out := &protocol.ThreadArchived{
		BaseMessage: threadBase(protocol.TypeThreadArchived),
		RequestID:   msg.RequestID, Threads: []protocol.ThreadArchivedEntry{},
	}
	if msg.Query != "" {
		hits, err := svc.store.Search(ctx, p.ID, msg.Query, msg.Limit)
		if err != nil {
			g.sendThreadError(client, msg.RequestID, threads.Code(err), "Search is unavailable")
			return
		}
		out.Query = msg.Query
		list := make([]threads.Thread, 0, len(hits))
		for _, h := range hits {
			out.Threads = append(out.Threads, protocol.ThreadArchivedEntry{
				ThreadInfo: g.threadInfo(h.Thread, days), Snippet: h.Snippet, MessageID: h.Message,
			})
			list = append(list, h.Thread)
		}
		g.withMemoStates(ctx, p.ID, days, out.Threads, list)
		g.sendThreadFrame(client, out, msg.RequestID)
		return
	}
	list, next, err := svc.store.Archived(ctx, p.ID, msg.Cursor, msg.Limit)
	if err != nil {
		g.sendThreadError(client, msg.RequestID, threads.Code(err), "The archived list is unavailable")
		return
	}
	for _, t := range list {
		out.Threads = append(out.Threads, protocol.ThreadArchivedEntry{ThreadInfo: g.threadInfo(t, days)})
	}
	out.Next = next
	g.withMemoStates(ctx, p.ID, days, out.Threads, list)
	g.sendThreadFrame(client, out, msg.RequestID)
}

// threadSettingsFrame describes principalID's settings.
func (g *Gateway) threadSettingsFrame(ctx context.Context, principalID, requestID string) *protocol.ThreadSettings {
	svc := g.threadsSvc
	p, _ := principal.Parse(principalID)
	chosen, _ := svc.store.RetentionChoice(ctx, principalID)
	out := &protocol.ThreadSettings{
		BaseMessage:      threadBase(protocol.TypeThreadSettings),
		RequestID:        requestID,
		RetentionDays:    svc.retentionDays(principalID, chosen),
		Chosen:           chosen != nil,
		DefaultDays:      svc.policy.Effective(p.IsMember(), nil),
		RetentionChoices: append([]int(nil), threads.RetentionChoices...),
		Pruning:          threads.PruningMemoFirst,
		Deletion:         g.threadDeletionMode(),
		MaxOpen:          threads.MaxOpen,
		MaxKept:          threads.MaxKept,
	}
	if p.IsMember() {
		out.MaxDays = svc.policy.MemberMaxDays
	}
	out.SummaryReviewDays = int(g.threadSummaryReview() / (24 * time.Hour))
	if st, err := svc.store.RetentionStatus(ctx); err == nil {
		out.ClockAnomaly = st.Anomaly
		if out.Deletion != threads.DeletionOff {
			out.DeletionEnabledAt = rfc3339(st.EnabledAt)
		}
		if out.Deletion == threads.DeletionOn {
			out.SummariesEnabledAt = rfc3339(st.SummariesEnabledAt)
		}
	}
	return out
}

// handleThreadSettings gets or sets the principal's archive retention. A
// change is sent to every device of the principal; their archived
// threads' expiry follows from it (clients read thread_archived again).
func (g *Gateway) handleThreadSettings(client *Client, msg *protocol.ThreadSettingsRequest) {
	if !g.threadGate(client, msg.RequestID) {
		return
	}
	ctx := context.Background()
	svc := g.threadSvc()
	p := client.TurnPrincipal()
	if msg.RetentionDays == nil {
		g.sendThreadFrame(client, g.threadSettingsFrame(ctx, p.ID, msg.RequestID), msg.RequestID)
		return
	}
	if err := svc.policy.Allowed(p.IsMember(), *msg.RetentionDays); err != nil {
		code := "invalid_request"
		if errors.Is(err, threads.ErrNotAllowed) {
			code = "not_allowed"
		}
		g.sendThreadError(client, msg.RequestID, code, err.Error())
		return
	}
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if cur, err := svc.store.RetentionChoice(ctx, p.ID); err == nil && cur != nil && *cur == *msg.RetentionDays {
		// Unchanged: answered, not pushed.
		g.sendThreadFrame(client, g.threadSettingsFrame(ctx, p.ID, msg.RequestID), msg.RequestID)
		return
	}
	if err := svc.store.SetRetentionChoice(ctx, p.ID, *msg.RetentionDays); err != nil {
		g.logger.Warn("threads: retention not saved", "error", err)
		g.sendThreadError(client, msg.RequestID, "unavailable", "Settings are unavailable")
		return
	}
	for _, c := range g.threadClients(p.ID) {
		rid := ""
		if c == client {
			rid = msg.RequestID
		}
		g.sendThreadFrame(c, g.threadSettingsFrame(ctx, p.ID, rid), rid)
	}
}

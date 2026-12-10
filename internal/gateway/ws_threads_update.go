package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"conduit/internal/protocol"
	"conduit/internal/threads"
)

// thread_update: every change is applied on the gateway, sent to every
// threads.v1 connection of the principal (the sender included) as
// thread_op frames carrying the update's request_id and the sender's
// client name (by), and then answered to the sender with thread_ack, or
// with an error_response carrying the request_id. A request that changes
// nothing (a resent create, an auto title over a manual one) is acked with
// changed false and sends no op. thread_update frames of one connection
// are handled on its read loop, so they apply in the order they arrived.

func (g *Gateway) handleThreadUpdate(client *Client, msg *protocol.ThreadUpdate) {
	if !g.threadGate(client, msg.RequestID) {
		return
	}
	svc := g.threadSvc()
	ctx := context.Background()
	p := client.TurnPrincipal()
	cause := updateCause(client, msg)
	spec := msg.Thread
	needThread := func() bool {
		if spec == nil || !threads.ValidID(spec.ID) {
			g.sendThreadError(client, msg.RequestID, "invalid_request", "A valid thread id is required")
			return false
		}
		return true
	}
	var (
		t       threads.Thread
		rev     int64
		changed bool
		err     error
	)
	switch msg.Action {
	case "create":
		if !needThread() {
			return
		}
		g.threadCreate(ctx, client, msg)
		return
	case "adopt":
		g.threadAdopt(ctx, client, msg)
		return
	case "reorder":
		svc.mu.Lock()
		var order []string
		order, rev, changed, err = svc.store.Reorder(ctx, p.ID, msg.Order)
		if err == nil && changed {
			g.deliverThreadOpLocked(p.ID, cause.stamp(&protocol.ThreadOp{Op: protocol.ThreadOpOrder, Rev: rev, Order: order}))
		}
		svc.mu.Unlock()
		g.finishThreadUpdate(client, msg, "", rev, changed, err)
		return
	case "rename":
		if !needThread() {
			return
		}
		title, ok := threads.CleanTitle(spec.Title)
		if !ok {
			g.sendThreadError(client, msg.RequestID, "invalid_request", "A title is required")
			return
		}
		auto := spec.TitleAuto != nil && *spec.TitleAuto
		svc.mu.Lock()
		t, rev, changed, err = svc.store.Rename(ctx, p.ID, spec.ID, title, auto)
	case "archive":
		if !needThread() {
			return
		}
		svc.mu.Lock()
		t, rev, changed, err = svc.store.Archive(ctx, p.ID, spec.ID, threads.ArchivedByUser)
		if err == nil && changed && g.ws != nil {
			// Closing a thread stops its work, as closing it did before
			// threads were synced.
			g.turns().StopTree(t.SessionKey)
		}
	case "unarchive":
		if !needThread() {
			return
		}
		svc.mu.Lock()
		t, rev, changed, err = svc.store.Unarchive(ctx, p.ID, spec.ID)
	case "keep", "unkeep":
		if !needThread() {
			return
		}
		svc.mu.Lock()
		t, rev, changed, err = svc.store.SetKeep(ctx, p.ID, spec.ID, msg.Action == "keep")
		if err == nil && changed && t.Archived() {
			// An archived thread is not in the open list: its new keep
			// state is read from thread_archived. The rev still moves so
			// every device knows something changed.
			g.deliverThreadOpLocked(p.ID, cause.stamp(&protocol.ThreadOp{Op: protocol.ThreadOpRemove, Rev: rev, ID: t.ID, Reason: "archived"}))
			svc.mu.Unlock()
			g.finishThreadUpdate(client, msg, t.ID, rev, true, nil)
			return
		}
	case "policy":
		if !needThread() {
			return
		}
		on := spec.StopOnDisconnect != nil && *spec.StopOnDisconnect
		svc.mu.Lock()
		t, rev, changed, err = svc.store.SetPolicy(ctx, p.ID, spec.ID, on, spec.GraceSeconds)
		if err == nil && g.ws != nil {
			g.ws.disconnect.set(t.SessionKey, t.StopOnDisconnect, t.GraceSeconds)
		}
	default:
		g.sendThreadError(client, msg.RequestID, "invalid_request", "Unknown thread action")
		return
	}
	if err == nil && changed {
		g.deliverThreadPutByLocked(t, rev, cause)
	}
	// An unarchive is answered with the thread it brought back (also when
	// it was open already), so the sender needs no further op.
	var result *protocol.ThreadInfo
	if err == nil && msg.Action == "unarchive" {
		info := g.threadInfo(t, 0)
		result = &info
	}
	svc.mu.Unlock()
	g.finishThreadUpdateWith(client, msg, t.ID, rev, changed, err, result)
}

// finishThreadUpdate answers the sender.
func (g *Gateway) finishThreadUpdate(client *Client, msg *protocol.ThreadUpdate, id string, rev int64, changed bool, err error) {
	g.finishThreadUpdateWith(client, msg, id, rev, changed, err, nil)
}

// finishThreadUpdateWith answers the sender, with the resulting thread
// when there is one to return.
func (g *Gateway) finishThreadUpdateWith(client *Client, msg *protocol.ThreadUpdate, id string, rev int64, changed bool, err error, thread *protocol.ThreadInfo) {
	if err != nil {
		code := threads.Code(err)
		if code == "unavailable" {
			g.logger.Warn("threads: update failed", "action", msg.Action, "thread", id, "error", err)
		}
		g.sendThreadError(client, msg.RequestID, code, threadErrorText(err))
		return
	}
	g.sendThreadFrame(client, &protocol.ThreadAck{
		BaseMessage: threadBase(protocol.TypeThreadAck),
		RequestID:   msg.RequestID, Action: msg.Action, Rev: rev, Changed: changed, ID: id, Thread: thread,
	}, msg.RequestID)
}

func threadErrorText(err error) string {
	switch {
	case errors.Is(err, threads.ErrNotFound):
		return "No such thread"
	case errors.Is(err, threads.ErrLimit):
		return fmt.Sprintf("At most %d threads can be open; archive one first", threads.MaxOpen)
	case errors.Is(err, threads.ErrKeepCap):
		return fmt.Sprintf("At most %d threads can be kept", threads.MaxKept)
	case errors.Is(err, threads.ErrMain):
		return "The Main thread cannot be renamed, archived or kept"
	case errors.Is(err, threads.ErrArchived):
		return "That thread is archived; unarchive it first"
	case errors.Is(err, threads.ErrConflict):
		return "This connection cannot use that session"
	case errors.Is(err, threads.ErrInvalid):
		return "Invalid thread request"
	}
	return "The thread list is unavailable"
}

// threadCreate makes a new session (the shape session_switch create uses)
// and the thread on it. An id the principal has already answers with that
// thread and makes no session, so a resent create is harmless.
func (g *Gateway) threadCreate(ctx context.Context, client *Client, msg *protocol.ThreadUpdate) {
	svc := g.threadsSvc
	p := client.TurnPrincipal()
	spec := msg.Thread
	if !threads.ValidClientID(spec.ID) {
		g.sendThreadError(client, msg.RequestID, "invalid_request", "A thread id is \"t-\" and up to 64 letters, digits, '_' or '-'")
		return
	}
	title, ok := threads.CleanTitle(spec.Title)
	if !ok {
		title = "Thread"
	}
	auto := spec.TitleAuto == nil || *spec.TitleAuto
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if existing, err := svc.store.Get(ctx, p.ID, spec.ID); err == nil {
		if existing.Archived() {
			g.finishThreadUpdate(client, msg, existing.ID, 0, false, threads.ErrArchived)
			return
		}
		rev, _ := svc.store.Rev(ctx, p.ID)
		g.finishThreadUpdate(client, msg, existing.ID, rev, false, nil)
		return
	}
	if n, err := svc.store.OpenCount(ctx, p.ID); err != nil || n >= threads.MaxOpen {
		if err == nil {
			err = threads.ErrLimit
		}
		g.finishThreadUpdate(client, msg, spec.ID, 0, false, err)
		return
	}
	userID := wsIdentity(client)
	channelID := fmt.Sprintf("tui_%s_%d", userID, time.Now().UnixNano())
	session, err := g.sessions.GetOrCreateSession(userID, channelID)
	if err == nil {
		_, err = g.sessions.StampSessionPrincipal(session.Key, p.ID)
	}
	if err != nil {
		g.finishThreadUpdate(client, msg, spec.ID, 0, false, fmt.Errorf("create session: %w", err))
		return
	}
	t, rev, changed, err := svc.store.Create(ctx, p.ID, spec.ID, title, auto, session.Key)
	if err == nil && changed {
		g.deliverThreadPutByLocked(t, rev, updateCause(client, msg))
	}
	g.finishThreadUpdate(client, msg, spec.ID, rev, changed, err)
}

// threadAdopt registers threads the client kept on its own before the
// gateway kept them. Each entry is checked like a session the connection
// names: the session must exist, be one this connection may open and not
// be recorded for another principal; every such refusal is the same
// "forbidden", so it reveals nothing about sessions the caller cannot see.
// Main's session (current, a topic included, or home) then maps to Main;
// any other must live on a WebSocket/TUI channel and not be a topic's.
// Every adopted entry carries the resulting thread; one that named a
// thread the gateway already had carries mapped_to and sends no op.
func (g *Gateway) threadAdopt(ctx context.Context, client *Client, msg *protocol.ThreadUpdate) {
	if len(msg.Threads) == 0 || len(msg.Threads) > threads.MaxAdoptBatch {
		g.sendThreadError(client, msg.RequestID, "invalid_request", fmt.Sprintf("Adopt 1 to %d threads at a time", threads.MaxAdoptBatch))
		return
	}
	svc := g.threadsSvc
	p := client.TurnPrincipal()
	cause := updateCause(client, msg)
	ack := &protocol.ThreadAck{BaseMessage: threadBase(protocol.TypeThreadAck), RequestID: msg.RequestID, Action: "adopt"}
	refuse := func(local string, err error, known adoptKnown) {
		r := protocol.ThreadRefused{LocalID: local, Code: threads.Code(err), Message: threadErrorText(err)}
		if local == threads.MainID {
			r.Reason, r.RegisteredAs = known.reason, known.registeredAs
		}
		ack.Refused = append(ack.Refused, r)
	}
	adopted := func(local string, t threads.Thread, mapped bool) {
		info := g.threadInfo(t, 0)
		a := protocol.ThreadAdopted{LocalID: local, ID: t.ID, Thread: &info}
		if mapped {
			a.MappedTo = t.ID
		}
		ack.Adopted = append(ack.Adopted, a)
	}
	svc.mu.Lock()
	defer svc.mu.Unlock()
	for _, spec := range msg.Threads {
		local := spec.ID
		if !threads.ValidID(spec.ID) || spec.SessionKey == "" {
			refuse(local, threads.ErrInvalid, adoptKnown{})
			continue
		}
		s, err := g.sessions.GetSession(spec.SessionKey)
		if err != nil || s == nil || !wsCanAccessSession(client, s) || sessionThreadPrincipal(client, s) != p {
			refuse(local, threads.ErrConflict, adoptKnown{})
			continue
		}
		if main, err := svc.store.Get(ctx, p.ID, threads.MainID); err == nil && (main.SessionKey == s.Key || main.HomeSessionKey == s.Key) {
			adopted(local, main, true)
			continue
		}
		if isTopicSessionKey(s.Key) {
			refuse(local, threads.ErrConflict, adoptKnown{reason: "topic_session"})
			continue
		}
		if !strings.HasPrefix(s.ChannelID, "tui_") {
			refuse(local, threads.ErrConflict, adoptKnown{reason: "not_chat_session"})
			continue
		}
		title, ok := threads.CleanTitle(spec.Title)
		if !ok {
			title = "Thread"
		}
		auto := spec.TitleAuto != nil && *spec.TitleAuto
		id := spec.ID
		if id == threads.MainID {
			// A device's local Main that is not the principal's Main
			// becomes a thread of its own, under a fresh id.
			id = threads.HomeThreadID(s.Key)
			if !ok || spec.Title == "" {
				title, _ = threads.CleanTitle("Main (" + s.UserID + ")")
			}
		}
		res, rev, err := svc.store.Adopt(ctx, p.ID, id, title, auto, s.Key, newThreadID)
		if err != nil {
			refuse(local, err, adoptKnown{})
			continue
		}
		if res.Err != nil {
			refuse(local, res.Err, g.adoptRefusalKnown(ctx, p.ID, s.Key, res.Err))
			continue
		}
		ack.Rev = rev
		if res.Created {
			ack.Changed = true
			g.deliverThreadPutByLocked(res.Thread, rev, cause)
		}
		adopted(local, res.Thread, !res.Created)
	}
	if ack.Rev == 0 {
		ack.Rev, _ = svc.store.Rev(ctx, p.ID)
	}
	g.sendThreadFrame(client, ack, msg.RequestID)
}

// adoptKnown is what a refusal of the local Main entry tells the client
// about a session it may use: why (reason) and the thread the session
// already is (registered_as).
type adoptKnown struct {
	reason       string
	registeredAs string
}

// adoptRefusalKnown explains a store refusal of a session the principal
// may use: a session that is already one of its archived threads names
// that thread. svc.mu is held.
func (g *Gateway) adoptRefusalKnown(ctx context.Context, principalID, sessionKey string, err error) adoptKnown {
	if !errors.Is(err, threads.ErrArchived) {
		return adoptKnown{}
	}
	t, gerr := g.threadsSvc.store.BySession(ctx, sessionKey)
	if gerr != nil || t.Principal != principalID {
		return adoptKnown{}
	}
	return adoptKnown{reason: "registered_archived", registeredAs: t.ID}
}

// newThreadID makes a thread id for an adopted thread whose local id is
// taken.
func newThreadID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "t-" + hex.EncodeToString(b)
}

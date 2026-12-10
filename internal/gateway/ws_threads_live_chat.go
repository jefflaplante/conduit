package gateway

import (
	"fmt"
	"time"

	"conduit/internal/principal"
	"conduit/internal/protocol"
)

// Cross-device steering and interrupt (thread sync Phase 3,
// threads.live.v1; docs/rich-client.md "Live mirror, steering,
// interrupt").

// liveSteerScope is the steering scope of a live connection's turn: the
// principal's session, so a message from another live device of the same
// principal is folded into the running turn (whose frames that device
// receives as mirrors). Never across principals: the scope names the
// principal, and the steering box checks it again.
func liveSteerScope(p principal.Principal, sessionKey string) string {
	return "live:" + p.ID + ":" + sessionKey
}

// liveStop stops the session's running turn and the turns queued behind
// it (as /stop), recording the stopping connection's client name against
// the running turn's id for its stream_end.
func (g *Gateway) liveStop(client *Client, sessionKey string) StopResult {
	name := ""
	if client != nil {
		name = client.ClientName()
	}
	return g.turns().StopTreeAs(sessionKey, name)
}

// sendChatRefusal answers a chat_message with an error that echoes its
// request id.
func (g *Gateway) sendChatRefusal(client *Client, sessionKey, requestID, code, message string) {
	g.sendToClient(client, &protocol.ErrorResponse{
		BaseMessage: protocol.BaseMessage{
			Type:      protocol.TypeErrorResponse,
			ID:        fmt.Sprintf("err_%d", time.Now().UnixNano()),
			Timestamp: time.Now(),
		},
		SessionKey: sessionKey,
		Code:       code,
		Message:    message,
		RequestID:  requestID,
	})
}

// liveSteerStored tells the principal's live connections that have the
// session open, other than the sender, about a message folded into the
// running turn (TurnRunner.steerStored). Called inside the running turn,
// before the tool loop goes on. While the session's live turn runs, the
// frame is one of its frames: numbered, ordered with the others and kept
// for a late joiner's catch-up (the sender's sequence skips that number).
func (g *Gateway) liveSteerStored(sessionKey string, req TurnRequest, msgID string) {
	if msgID == "" || req.ClientID == "" || !req.Principal.Valid() {
		return
	}
	text := req.StoreText
	if text == "" {
		text = req.Text
	}
	now := time.Now()
	frame := &protocol.ThreadLiveMessage{
		BaseMessage: protocol.BaseMessage{Type: protocol.TypeThreadLiveMessage, ID: fmt.Sprintf("tm_%d", now.UnixNano()), Timestamp: now},
		SessionKey:  sessionKey,
		RequestID:   req.RequestID,
		Steered:     true,
		By:          req.ClientName,
		Message:     *liveMessage(msgID, "user", text, nil, now),
	}
	if lt := g.liveTurns().get(sessionKey); lt != nil {
		if lt.principal != req.Principal {
			return
		}
		frame.IntoRequestID = lt.requestID
		if lt.deliverSteer(frame, req.ClientID) {
			return
		}
	}
	for _, c := range g.liveWatchers(req.Principal, sessionKey, nil) {
		if c.ID != req.ClientID {
			g.sendToClient(c, frame) // the sender is told by its steered notice
		}
	}
}

// deliverSteer numbers a folded message as a frame of the turn and sends
// it to the turn's live connections other than the sender (by connection
// id), then buffers it. False once the turn ended.
func (lt *wsLiveTurn) deliverSteer(frame *protocol.ThreadLiveMessage, senderID string) bool {
	lt.preCheck()
	lt.mu.Lock()
	if lt.ended {
		lt.mu.Unlock()
		return false
	}
	lt.seq++
	seq := lt.seq
	if s := lt.starter; s != nil && !s.Gone() && s.LiveCapable() && s.ID != senderID {
		lt.enqueueLocked(s, stamp(frame, seq, false, "", false))
	}
	for _, c := range lt.liveRecipientsLocked() {
		if !lt.seen[c] {
			lt.catchUpLocked(c)
		}
		if c.ID != senderID {
			lt.enqueueLocked(c, stamp(frame, seq, true, "", false))
		}
	}
	lt.bufferLocked(frame, seq)
	lt.unlockAndFlush()
	return true
}

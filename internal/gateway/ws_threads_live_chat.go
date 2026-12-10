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
// it (as /stop), recording the stopping connection's client name for the
// stopped turn's stream_end.
func (g *Gateway) liveStop(client *Client, sessionKey string) StopResult {
	g.noteStopper(client, sessionKey)
	return g.turns().StopTree(sessionKey)
}

// noteStopper records who is stopping the session's running WebSocket turn.
func (g *Gateway) noteStopper(client *Client, sessionKey string) {
	if lt := g.liveTurns().get(sessionKey); lt != nil && client != nil && client.TurnPrincipal() == lt.principal {
		lt.stopRecord(client.ClientName())
	}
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
// before the tool loop goes on, so it precedes any frame produced after
// the fold.
func (g *Gateway) liveSteerStored(sessionKey string, req TurnRequest, msgID string) {
	if msgID == "" || req.ClientID == "" || !req.Principal.Valid() {
		return
	}
	into := ""
	if lt := g.liveTurns().get(sessionKey); lt != nil {
		if lt.principal != req.Principal {
			return
		}
		into = lt.requestID
	}
	text := req.StoreText
	if text == "" {
		text = req.Text
	}
	now := time.Now()
	frame := &protocol.ThreadLiveMessage{
		BaseMessage:   protocol.BaseMessage{Type: protocol.TypeThreadLiveMessage, ID: fmt.Sprintf("tm_%d", now.UnixNano()), Timestamp: now},
		SessionKey:    sessionKey,
		RequestID:     req.RequestID,
		IntoRequestID: into,
		Steered:       true,
		By:            req.ClientName,
		Message:       *liveMessage(msgID, "user", text, nil, now),
	}
	for _, c := range g.liveWatchers(req.Principal, sessionKey, nil) {
		if c.ID == req.ClientID {
			continue // the sender is told by its steered notice
		}
		g.sendToClient(c, frame)
	}
}

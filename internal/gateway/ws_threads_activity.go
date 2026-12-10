package gateway

import (
	"fmt"
	"time"

	"conduit/internal/protocol"
	"conduit/internal/sessions"
)

// Thread frames that are not list changes: the chat refusal for an
// archived thread and the thread.busy sent when a message is written to a
// thread's session outside a turn.

// sendArchivedChatError refuses a threads.v1 connection's chat into an
// archived thread: code archived, with the chat's request_id and the
// thread's id, so the client can match the refusal and offer to unarchive.
func (g *Gateway) sendArchivedChatError(client *Client, sessionKey, requestID string) {
	var threadID string
	if svc := g.threadsActive(); svc != nil {
		if ref, ok := svc.ref(sessionKey); ok {
			threadID = ref.ID
		}
	}
	now := time.Now()
	g.sendToClient(client, &protocol.ErrorResponse{
		BaseMessage: protocol.BaseMessage{Type: protocol.TypeErrorResponse, ID: fmt.Sprintf("err_%d", now.UnixNano()), Timestamp: now},
		SessionKey:  sessionKey, Code: "archived", Message: "This thread is archived; unarchive it to continue",
		RequestID: requestID, ThreadID: threadID,
	})
}

// addOutOfTurnMessage is the one way the gateway writes a message to a
// session outside a turn (inter-session deliveries, approval notes,
// restart notices). When the session is an open thread, its principal's
// threads.v1 connections are sent thread.busy with the new count and
// activity, so other devices fetch it; for any other session this costs
// one in-memory index lookup (threadBusyChanged), no database read.
func (g *Gateway) addOutOfTurnMessage(sessionKey, role, content string, metadata map[string]string) (*sessions.Message, error) {
	m, err := g.sessions.AddMessage(sessionKey, role, content, metadata)
	if err != nil {
		return nil, err
	}
	g.threadBusyChanged(sessionKey)
	return m, nil
}

package gateway

import (
	"context"
	"strings"
	"sync"
	"testing"

	"conduit/internal/ai"
	"conduit/internal/protocol"
	"conduit/internal/sessions"
)

// scriptedProvider answers with its replies in order and keeps every request.
type scriptedProvider struct {
	mu      sync.Mutex
	replies []string
	reqs    [][]ai.ChatMessage
}

func (p *scriptedProvider) Name() string { return "testprov" }

func (p *scriptedProvider) GenerateResponse(_ context.Context, req *ai.GenerateRequest) (*ai.GenerateResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reqs = append(p.reqs, append([]ai.ChatMessage(nil), req.Messages...))
	reply := "ok"
	if len(p.replies) > 0 {
		reply, p.replies = p.replies[0], p.replies[1:]
	}
	return &ai.GenerateResponse{Content: reply, FinishReason: "stop"}, nil
}

// A reply that reports a delete with no tool call is challenged once; when
// the model repeats it, the stored and delivered reply carries the gateway's
// note, and the next turn shows the model the gateway's record of it.
func TestTurn_FalseClaimIsMarkedAndReplayed(t *testing.T) {
	gw, store, _ := newTurnTestGateway(t)
	gw.setLifecycleCtx(context.Background())
	p := &scriptedProvider{replies: []string{
		"Deleted chains/test.json and removed the tiles.", // turn 1
		"Yes, I deleted chains/test.json.",                // turn 1, after the challenge
		"Let me check.",                                   // turn 2
	}}
	gw.ai.RegisterProvider("testprov", p)

	in := func(text string) {
		gw.handleIncomingMessage(context.Background(), &protocol.IncomingMessage{ChannelID: "telegram", UserID: "42", Text: text})
	}
	in("clean up the test chain")

	sess, _ := store.GetOrCreateSession("42", "telegram")
	msgs, err := store.GetMessages(sess.Key, 10)
	if err != nil {
		t.Fatal(err)
	}
	var reply *sessions.Message
	for i := range msgs {
		if msgs[i].Role == "assistant" {
			reply = &msgs[i]
		}
	}
	if reply == nil {
		t.Fatalf("no stored reply in %+v", msgs)
	}
	if !strings.HasSuffix(reply.Content, strings.TrimSpace(ai.UnverifiedNote)) {
		t.Errorf("stored reply has no gateway note: %q", reply.Content)
	}
	if reply.Metadata[sessions.MetaClaimUnverified] != "true" {
		t.Errorf("stored reply metadata = %v", reply.Metadata)
	}
	if len(p.reqs) != 2 {
		t.Fatalf("turn 1 made %d provider calls, want 2 (reply + one challenge)", len(p.reqs))
	}
	if last := p.reqs[1][len(p.reqs[1])-1]; !strings.Contains(last.Content, "Gateway check") {
		t.Errorf("second call does not end with the challenge: %q", last.Content)
	}

	in("is it really gone?")
	if len(p.reqs) != 3 {
		t.Fatalf("turn 2 made %d provider calls, want 1", len(p.reqs)-2)
	}
	last := p.reqs[2][len(p.reqs[2])-1]
	if last.Role != "user" || !strings.HasPrefix(last.Content, "[Gateway record of your previous reply: no tool call was made") ||
		!strings.HasSuffix(last.Content, "is it really gone?") {
		t.Errorf("turn 2 user message = %q", last.Content)
	}
}

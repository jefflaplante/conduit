package gateway

import (
	"context"
	"testing"

	"conduit/internal/protocol"
)

// nextOfType drains the client's queue until a message of the given type.
func nextOfType(t *testing.T, c *Client, typ string) map[string]interface{} {
	t.Helper()
	for i := 0; i < 8; i++ {
		msg := drainClientMessage(t, c)
		if msg["type"] == typ {
			return msg
		}
	}
	t.Fatalf("no %s message was sent", typ)
	return nil
}

func TestSessionInfoDescribesTheSession(t *testing.T) {
	gw, store, _ := newTestGatewayWithRouter(t)
	sess, err := store.GetOrCreateSession("user1", "ws_test")
	if err != nil {
		t.Fatal(err)
	}

	// Defaults: the provider's model and its configured window.
	info := gw.buildSessionInfo(sess)
	if info.Model != "llama3" || !info.ModelIsDefault || info.Provider != "testprov" || info.ContextWindow != 8000 {
		t.Fatalf("default info = %+v", info)
	}
	if info.ContextTokens != 0 || len(info.Commands) == 0 {
		t.Fatalf("default info = %+v", info)
	}
	// Aliases come sorted, so a picker is stable.
	if len(info.Models) != 3 || info.Models[0].Alias != "custom" || info.Models[1].Alias != "haiku" || info.Models[2].Alias != "sonnet" {
		t.Fatalf("models = %+v", info.Models)
	}

	// After a turn and a model switch.
	_ = store.SetSessionContextBatch(sess.Key, map[string]string{
		"model": "claude-haiku-4-5-20251001", "last_prompt_tokens": "1234",
	})
	sess, _ = store.GetSession(sess.Key)
	info = gw.buildSessionInfo(sess)
	if info.Model != "claude-haiku-4-5-20251001" || info.ModelIsDefault || info.ContextTokens != 1234 {
		t.Fatalf("switched info = %+v", info)
	}
	current := ""
	for _, m := range info.Models {
		if m.Current {
			current += m.Alias
		}
	}
	if current != "haiku" {
		t.Fatalf("current alias = %q, want haiku", current)
	}

	// No session yet: what a new one would start with.
	if none := gw.buildSessionInfo(nil); none.Model != "llama3" || none.ContextTokens != 0 {
		t.Fatalf("info without a session = %+v", none)
	}
}

func TestSessionInfoFollowsCommandsForClientsThatAskedForIt(t *testing.T) {
	gw, store, _ := newTestGatewayWithRouter(t)
	sess, err := store.GetOrCreateSession("user1", "ws_test")
	if err != nil {
		t.Fatal(err)
	}
	_ = store.SetSessionContext(sess.Key, "last_prompt_tokens", "5000")

	// A client that did not declare the capability gets the command
	// response and nothing else.
	plain := newTestWSClient("plain")
	gw.handleWebSocketCommandFromChat(context.Background(), plain, "ws_test", "user1", sess.Key, "/context")
	if msg := drainClientMessage(t, plain); msg["type"] != string(protocol.TypeCommandResponse) {
		t.Fatalf("first message = %v", msg["type"])
	}
	if len(plain.Send) != 0 {
		t.Fatalf("a client without session.info.v1 was sent %d extra message(s)", len(plain.Send))
	}

	rich := newTestWSClient("rich")
	rich.setSessionInfoCapable(true)
	gw.handleWebSocketCommandFromChat(context.Background(), rich, "ws_test", "user1", sess.Key, "/reset")
	info := nextOfType(t, rich, string(protocol.TypeSessionInfo))
	if info["session_key"] != sess.Key || info["model"] != "llama3" {
		t.Fatalf("session_info = %v", info)
	}
	if _, has := info["context_tokens"]; has {
		t.Fatalf("context_tokens survived /reset: %v", info["context_tokens"])
	}

	// A hello with the capability is answered with the info as well.
	hello := newTestWSClient("hello")
	gw.handleClientHello(hello, &protocol.ClientHello{
		Client: "aegis-test", Capabilities: []string{protocol.CapabilitySessionInfoV1}, SessionKey: sess.Key,
	})
	if got := nextOfType(t, hello, string(protocol.TypeSessionInfo)); got["session_key"] != sess.Key {
		t.Fatalf("hello session_info = %v", got)
	}
}

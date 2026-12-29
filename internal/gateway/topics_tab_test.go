package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"conduit/internal/protocol"
	"conduit/internal/tui"
)

// The owner's terminal, over WebSocket: the tab /topic is typed in moves to
// the topic and home again; a client with a canvas is left alone.
func TestOwnerTopicMovesTheTab(t *testing.T) {
	gw, store, home := newWSTopicGateway(t)
	c := newTestWSClient("c1")
	tab, err := store.GetOrCreateSession(wsUser, wsChannel+"_7")
	if err != nil {
		t.Fatal(err)
	}
	send := func(c *Client, key, text string) (opened, answered string) {
		gw.handleWebSocketCommand(context.Background(), c, &protocol.CommandMessage{SessionKey: key, Command: text})
		for _, m := range drainAll(t, c) {
			if m["type"] == string(protocol.TypeSessionSwitch) {
				opened, _ = m["session_key"].(string)
			}
			if m["type"] == string(protocol.TypeCommandResponse) {
				answered, _ = m["session_key"].(string)
			}
		}
		return opened, answered
	}
	opened, answered := send(c, home.Key, "/topic trip")
	trip := wsTopic(t, gw, "trip").SessionKey
	if opened != trip || answered != trip {
		t.Fatalf("opened %q, answered in %q, want %s", opened, answered, trip)
	}
	if got := wsChatSession(t, gw, c, trip); got != trip {
		t.Fatalf("the next message went to %s", got)
	}
	if opened, _ = send(c, tab.Key, "/topic"); opened != "" {
		t.Fatal("a list moved another tab")
	}
	if opened, _ = send(c, trip, "/home"); opened != home.Key {
		t.Fatalf("/home opened %q", opened)
	}
}

// The owner's terminal over SSH has topics too, with the same tab rule.
func TestDirectClientTopics(t *testing.T) {
	gw, store, _ := newWSTopicGateway(t)
	c := NewDirectClient(DirectClientConfig{ParentCtx: context.Background(), UserID: "u9", Sessions: store,
		AI: gw.ai, TopicCommand: gw.directTopicCommand})
	t.Cleanup(c.Close)
	tab, err := store.GetOrCreateSession("u9", "tui_u9_5")
	if err != nil {
		t.Fatal(err)
	}
	send := func(key, text string) (opened, reply string) {
		t.Helper()
		if err := c.SendChat(key, text); err != nil {
			t.Fatal(err)
		}
		for {
			switch m := drainOne(t, c, 5*time.Second).(type) {
			case tui.SessionSwitchedMsg:
				opened = m.Key
			case tui.CommandResponseMsg:
				if opened != "" && m.SessionKey != opened {
					t.Fatalf("answered in %s, the tab is in %s", m.SessionKey, opened)
				}
				return opened, m.Response
			}
		}
	}
	opened, reply := send(tab.Key, "/topic trip")
	if trip := wsTopic(t, gw, "trip").SessionKey; opened != trip || !strings.Contains(reply, "Current: [trip]") {
		t.Fatalf("opened %q: %s", opened, reply)
	}
	if home, _ := send(opened, "/home"); home == "" || isTopicSessionKey(home) {
		t.Fatalf("/home opened %q", home)
	}
}

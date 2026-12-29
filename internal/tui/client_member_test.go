package tui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"conduit/internal/protocol"
)

// A member's token may only act as its own user, so the client must not name
// one; the owner's still does.
func TestWSClientNamesNoUserForMember(t *testing.T) {
	for kind, want := range map[string]string{"": "laptop", "owner": "laptop", "member": ""} {
		got := make(chan map[string]any, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			up := websocket.Upgrader{Subprotocols: []string{"conduit-auth"}}
			conn, err := up.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			info := protocol.GatewayInfo{BaseMessage: protocol.BaseMessage{Type: protocol.TypeGatewayInfo}}
			if kind != "" {
				info.Principal = &protocol.PrincipalInfo{ID: "x", Kind: kind}
			}
			_ = conn.WriteJSON(info)
			var m map[string]any
			_, data, err := conn.ReadMessage()
			if err == nil && json.Unmarshal(data, &m) == nil {
				got <- m
			}
		}))
		c := NewWSClient("ws"+strings.TrimPrefix(srv.URL, "http"), "t", "laptop")
		if err := c.Connect(); err != nil {
			t.Fatal(err)
		}
		if err := c.CreateSession(); err != nil {
			t.Fatal(err)
		}
		select {
		case m := <-got:
			if user, _ := m["user_id"].(string); user != want {
				t.Errorf("principal %q: user_id = %q, want %q", kind, user, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no request")
		}
		c.Close()
		srv.Close()
	}
}

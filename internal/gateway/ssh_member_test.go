package gateway

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"conduit/internal/principal"
	"conduit/internal/tui"
)

// nextTUIMsg returns the next message of type T the client receives.
func nextTUIMsg[T tea.Msg](t *testing.T, c tui.GatewayClient) T {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		got := make(chan tea.Msg, 1)
		go func() { got <- c.ListenCmd()() }()
		select {
		case m := <-got:
			if v, ok := m.(T); ok {
				return v
			}
			if _, gone := m.(tui.DisconnectedMsg); gone {
				t.Fatalf("disconnected while waiting for %T", *new(T))
			}
		case <-timeout:
			t.Fatalf("no %T", *new(T))
		}
	}
}

// A member's SSH session is that member's WebSocket connection: own
// sessions, own turns, the member's commands; the owner's sessions are out
// of reach; and it ends when the member is disabled.
func TestMemberSSHClient(t *testing.T) {
	gw, store, p := newPrincipalGateway(t)
	gw.monitoring = &MonitoringService{}
	root := enableTestMembers(t, gw, "m_alice")
	owners, err := store.GetOrCreateSession("laptop", "tui_owner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddMessage(owners.Key, "user", "the owner's secret", nil); err != nil {
		t.Fatal(err)
	}

	c, err := gw.memberSSHClient("m_alice")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, ok := c.(*DirectClient); ok {
		t.Fatal("a member got the owner's in-process client")
	}
	if _, ok := c.(tui.ConfigEditing); ok {
		t.Fatal("a member's client can edit the config")
	}
	if m := c.ConnectCmd()(); m != (tui.ConnectedMsg{}) {
		t.Fatalf("connect: %#v", m)
	}
	if info := nextTUIMsg[tui.GatewayInfoMsg](t, c); !info.Member {
		t.Fatalf("not told that this is a member: %+v", info)
	}
	if err := c.CreateSession(); err != nil {
		t.Fatal(err)
	}
	mine := nextTUIMsg[tui.SessionCreatedMsg](t, c)

	_ = c.ListSessions()
	for _, s := range nextTUIMsg[tui.SessionListMsg](t, c).Sessions {
		if s.Key == owners.Key {
			t.Error("the owner's session is listed")
		}
	}
	_ = c.SwitchSession(owners.Key)
	if e := nextTUIMsg[tui.ErrorMsg](t, c); e.Code != "forbidden" {
		t.Errorf("switch to the owner's session: %+v", e)
	}
	_ = c.SendChat(owners.Key, "hello")
	if e := nextTUIMsg[tui.ErrorMsg](t, c); strings.Contains(e.Message, "secret") {
		t.Errorf("chat into the owner's session: %+v", e)
	}
	_ = c.SendChat(mine.Key, "hello")
	nextTUIMsg[tui.StreamEndMsg](t, c)
	if got := p.last(t); got.p.ID != "m_alice" || got.ownerTurn {
		t.Fatalf("the turn ran as %+v", got)
	}
	// It asked to be told why a turn waits.
	asked := false
	gw.ws.ClientMu.RLock()
	for _, wc := range gw.ws.Clients {
		asked = asked || wc.ssh && wc.TurnWaitCapable()
	}
	gw.ws.ClientMu.RUnlock()
	if !asked {
		t.Error("the terminal client did not ask for turn_wait")
	}
	if got := recordedPrincipal(t, store, mine.Key); got != "m_alice" {
		t.Errorf("session belongs to %q", got)
	}

	// Its connection has no token; it stays valid only as a member's.
	alice, _ := principal.Member("m_alice")
	if err := gw.wsTokenCheck(&Client{ssh: true, principal: alice}); err != nil {
		t.Errorf("check of a live member's SSH connection: %v", err)
	}
	if err := gw.wsTokenCheck(&Client{ssh: true, Owner: true, principal: principal.Owner}); err == nil {
		t.Error("an owner connection without a token passed")
	}

	setMemberDisabled(t, root, "m_alice")
	if _, err := gw.memberSSHClient("m_alice"); err == nil {
		t.Error("a disabled member got a client")
	}
	if err := gw.memberSSHAllowed("m_alice"); err == nil {
		t.Error("a disabled member may still sign in")
	}
	if err := gw.wsTokenCheck(&Client{ssh: true, principal: alice}); err == nil {
		t.Error("a disabled member's connection passed the check")
	}
	for _, id := range []string{"owner", "system", "", "m_nobody"} {
		if _, err := gw.memberSSHClient(id); err == nil {
			t.Errorf("%q got a client", id)
		}
	}
}

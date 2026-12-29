package gateway

import (
	"context"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"conduit/internal/auth"
	"conduit/internal/members"
	"conduit/internal/principal"
	internalssh "conduit/internal/ssh"
	"conduit/internal/tui"
)

// SSH sessions of household members.
//
// The owner's SSH session has the in-process DirectClient, which is the
// owner by construction. A member's never touches it: it is an ordinary
// member WebSocket connection over a pipe inside the process, so sessions,
// commands, tools, approvals and refusals are decided by the one code that
// decides them for a member's token.

// memberSSHKeysPath is the members' authorized keys file.
func (g *Gateway) memberSSHKeysPath() string {
	if g.members == nil {
		return ""
	}
	return filepath.Join(g.members.Root(), internalssh.MemberKeysFile)
}

// memberSSHAllowed says whether member id may have an SSH session now.
func (g *Gateway) memberSSHAllowed(id string) error {
	p, err := principal.Member(id)
	if err != nil {
		return err
	}
	return g.memberRefusal(p)
}

// memberSSHClient is the client of a session of member id.
func (g *Gateway) memberSSHClient(id string) (tui.GatewayClient, error) {
	p, err := principal.Member(id)
	if err != nil {
		return nil, err
	}
	if err := g.memberRefusal(p); err != nil {
		g.auditMember(members.Event{Event: members.EventIngressRefused, Principal: p.ID, Channel: "ssh", Reason: err.Error()})
		return nil, err
	}
	return tui.NewWSClientConn(func() (*websocket.Conn, error) { return g.dialMemberPipe(p) }), nil
}

// dialMemberPipe opens a member's WebSocket connection inside the process.
func (g *Gateway) dialMemberPipe(p principal.Principal) (*websocket.Conn, error) {
	near, far := net.Pipe()
	srv := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := g.memberRefusal(p); err != nil {
				http.Error(w, "Forbidden", http.StatusForbidden)
				return
			}
			g.openWebSocket(w, r, nil, wsSignIn{principal: p, name: "ssh", ssh: true, role: auth.RoleMember, explicitRole: true})
		}),
	}
	ln := &oneConnListener{conn: far}
	go func() { _ = srv.Serve(ln) }() // returns after the one connection, which lives on
	d := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
		NetDialContext:   func(context.Context, string, string) (net.Conn, error) { return near, nil },
	}
	conn, _, err := d.Dial("ws://member.invalid/ws", nil)
	if err != nil {
		_ = near.Close()
		_ = far.Close()
	}
	return conn, err
}

// oneConnListener accepts one connection.
type oneConnListener struct {
	once sync.Once
	conn net.Conn
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	var c net.Conn
	l.once.Do(func() { c = l.conn })
	if c == nil {
		return nil, errors.New("no more connections")
	}
	return c, nil
}

func (l *oneConnListener) Close() error   { return nil }
func (l *oneConnListener) Addr() net.Addr { return l.conn.LocalAddr() }

package ssh

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"conduit/internal/tui"
)

func line(s gossh.Signer) string { return string(gossh.MarshalAuthorizedKey(s.PublicKey())) }

func TestMemberKeys(t *testing.T) {
	dir := t.TempDir()
	owner, members := filepath.Join(dir, "authorized_keys"), filepath.Join(dir, "members", MemberKeysFile)
	own, alice, bob := newTestSigner(t), newTestSigner(t), newTestSigner(t)
	require.NoError(t, os.WriteFile(owner, []byte(line(own)), 0o600))

	fp, err := AddMemberKey(members, owner, "m_alice", strings.TrimSpace(line(alice))+" alice@laptop")
	require.NoError(t, err)
	_, err = AddMemberKey(members, owner, "m_bob", line(bob))
	require.NoError(t, err)

	for name, c := range map[string]struct{ id, key string }{
		"the owner's key":        {"m_alice", line(own)},
		"another member's key":   {"m_bob", line(alice)},
		"the owner as principal": {"owner", line(newTestSigner(t))},
		"no member id":           {"alice", line(newTestSigner(t))},
		"not a key":              {"m_alice", "hello"},
	} {
		_, err := AddMemberKey(members, owner, c.id, c.key)
		assert.Error(t, err, name)
	}

	keys, err := LoadMemberKeys(members)
	require.NoError(t, err)
	require.Len(t, keys, 2)
	assert.Equal(t, "m_alice", keys[0].Principal)
	assert.Equal(t, "alice@laptop", keys[0].Comment)
	assert.Equal(t, fp, keys[0].Fingerprint)
	info, err := os.Stat(members)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	// A member's line that lands in the owner's file is not the owner's key.
	data, err := os.ReadFile(members)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(owner, append([]byte(line(own)), data...), 0o600))
	owned, err := LoadAuthorizedKeys(owner)
	require.NoError(t, err)
	assert.Len(t, owned, 1)

	n, err := RemoveMemberKeys(members, func(k MemberKey) bool { return k.Principal == "m_alice" })
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	keys, _ = LoadMemberKeys(members)
	require.Len(t, keys, 1)
	assert.Equal(t, "m_bob", keys[0].Principal)
}

// Lines that do not name exactly one member let nobody in.
func TestMemberKeysBadLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys")
	a, b, c, d := newTestSigner(t), newTestSigner(t), newTestSigner(t), newTestSigner(t)
	require.NoError(t, os.WriteFile(path, []byte(
		line(a)+`principal="owner" `+line(b)+`principal="m_x",principal="m_y" `+line(c)+
			`principal="m_alice" `+line(d)+`principal="m_bob" `+line(d)), 0o600))
	keys, err := LoadMemberKeys(path)
	require.NoError(t, err)
	assert.Len(t, keys, 2)
	s := &memberKeyStore{path: path}
	id, listed := s.member(d.PublicKey())
	assert.True(t, listed)
	assert.Empty(t, id, "one key for two people is nobody's")
	_, listed = s.member(a.PublicKey())
	assert.False(t, listed)
}

type memberServer struct {
	addr                     string
	ownerSessions, memberFor atomic.Value
	refuse                   atomic.Bool
}

func startMemberServer(t *testing.T, ownerKeys, memberKeys string) *memberServer {
	t.Helper()
	ms := &memberServer{}
	ms.ownerSessions.Store("")
	ms.memberFor.Store("")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ms.addr = ln.Addr().String()
	srv, err := NewServer(SSHConfig{
		ListenAddr: ms.addr, HostKeyPath: filepath.Join(t.TempDir(), "host"),
		AuthorizedKeysPath: ownerKeys, MemberKeysPath: memberKeys,
		ShellSecurity: tui.ShellSecurityConfig{Enabled: true},
		ClientFactory: func(u string) tui.GatewayClient {
			ms.ownerSessions.Store(u)
			return tui.NewWSClient("ws://127.0.0.1:1/ws", "t", u)
		},
		MemberClient: func(id string) (tui.GatewayClient, error) {
			ms.memberFor.Store(id)
			return tui.NewWSClient("ws://127.0.0.1:1/ws", "t", ""), nil
		},
		MemberAllowed: func(string) error {
			if ms.refuse.Load() {
				return errors.New("disabled")
			}
			return nil
		},
	})
	require.NoError(t, err)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ms
}

// open signs in and opens a TUI; the channel closes when the server ends it.
func (ms *memberServer) open(t *testing.T, signers ...gossh.Signer) (<-chan struct{}, error) {
	t.Helper()
	c, err := gossh.Dial("tcp", ms.addr, &gossh.ClientConfig{
		User: "owner", Auth: []gossh.AuthMethod{gossh.PublicKeys(signers...)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(), Timeout: 5 * time.Second,
	})
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = c.Close() })
	s, err := c.NewSession()
	require.NoError(t, err)
	require.NoError(t, s.RequestPty("xterm", 40, 120, gossh.TerminalModes{}))
	require.NoError(t, s.Shell())
	done := make(chan struct{})
	go func() { _ = c.Wait(); close(done) }()
	return done, nil
}

func TestMemberSSHSession(t *testing.T) {
	dir := t.TempDir()
	ownerKeys, memberKeys := filepath.Join(dir, "authorized_keys"), filepath.Join(dir, "members", MemberKeysFile)
	own, alice := newTestSigner(t), newTestSigner(t)
	require.NoError(t, os.WriteFile(ownerKeys, []byte(line(own)), 0o600))
	_, err := AddMemberKey(memberKeys, ownerKeys, "m_alice", line(alice))
	require.NoError(t, err)

	t.Run("member", func(t *testing.T) {
		ms := startMemberServer(t, ownerKeys, memberKeys)
		done, err := ms.open(t, alice) // signs in as user "owner": the name counts for nothing
		require.NoError(t, err)
		require.Eventually(t, func() bool { return ms.memberFor.Load() == "m_alice" }, 5*time.Second, 10*time.Millisecond)
		assert.Empty(t, ms.ownerSessions.Load())
		ms.refuse.Store(true)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("a disabled member's session stayed open")
		}
		_, err = ms.open(t, alice)
		assert.Error(t, err, "a disabled member must not sign in")
	})
	t.Run("owner", func(t *testing.T) {
		ms := startMemberServer(t, ownerKeys, memberKeys)
		ms.refuse.Store(true) // is not asked about the owner
		_, err := ms.open(t, own)
		require.NoError(t, err)
		require.Eventually(t, func() bool { return ms.ownerSessions.Load() == "owner" }, 5*time.Second, 10*time.Millisecond)
		assert.Empty(t, ms.memberFor.Load())
	})
	t.Run("offering the owner's public key first", func(t *testing.T) {
		ms := startMemberServer(t, ownerKeys, memberKeys)
		// The server says yes to the owner's key and the signature is wrong
		// (it is alice's); then alice signs with her own.
		_, err := ms.open(t, forged{own.PublicKey(), alice}, alice)
		if err == nil {
			require.Eventually(t, func() bool { return ms.memberFor.Load() == "m_alice" }, 5*time.Second, 10*time.Millisecond)
		}
		assert.Empty(t, ms.ownerSessions.Load(), "never the owner")
	})
	t.Run("key removed", func(t *testing.T) {
		ms := startMemberServer(t, ownerKeys, memberKeys)
		done, err := ms.open(t, alice)
		require.NoError(t, err)
		require.Eventually(t, func() bool { return ms.memberFor.Load() == "m_alice" }, 5*time.Second, 10*time.Millisecond)
		_, err = RemoveMemberKeys(memberKeys, func(MemberKey) bool { return true })
		require.NoError(t, err)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the session of a removed key stayed open")
		}
	})
}

// forged offers a public key without having its private key.
type forged struct {
	pub gossh.PublicKey
	gossh.Signer
}

func (f forged) PublicKey() gossh.PublicKey { return f.pub }

// The standalone server has the owner's token only: members are refused, and
// so is a key that is in both files.
func TestMemberKeysRefusedWithoutMemberClient(t *testing.T) {
	dir := t.TempDir()
	ownerKeys, memberKeys := filepath.Join(dir, "a"), filepath.Join(dir, "m")
	own, alice := newTestSigner(t), newTestSigner(t)
	_, err := AddMemberKey(memberKeys, ownerKeys, "m_alice", line(alice))
	require.NoError(t, err)
	cfg := SSHConfig{HostKeyPath: filepath.Join(dir, "h"), AuthorizedKeysPath: ownerKeys, MemberKeysPath: memberKeys}
	_, err = NewServer(cfg)
	require.Error(t, err, "no owner key: nobody could sign in")

	require.NoError(t, os.WriteFile(ownerKeys, []byte(line(own)+line(alice)), 0o600))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv, err := NewServer(cfg)
	require.NoError(t, err)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	ms := &memberServer{addr: ln.Addr().String()}
	_, err = ms.open(t, alice)
	assert.Error(t, err)
}

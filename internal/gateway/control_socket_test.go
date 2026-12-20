package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// controlDir is a short private directory: t.TempDir paths can pass the
// unix socket address limit.
func controlDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "cs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	if err := os.Chmod(d, 0o700); err != nil {
		t.Fatal(err)
	}
	return d
}

func controlAsk(t *testing.T, path, line string) ControlAnswer {
	t.Helper()
	c, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := c.Write([]byte(line + "\n")); err != nil {
		t.Fatal(err)
	}
	raw, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var ans ControlAnswer
	if err := json.Unmarshal(raw, &ans); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	return ans
}

func TestControlSocketReloadsPlugins(t *testing.T) {
	h := newReloadHarness(t)
	path := filepath.Join(controlDir(t), "conduit.pid"+ControlSocketSuffix)
	h.gw.SetControlSocket(path)
	h.gw.startControlSocket()
	if h.gw.control == nil {
		t.Fatal("control socket not opened")
	}
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&os.ModeSocket == 0 || fi.Mode().Perm() != 0o600 {
		t.Fatalf("socket file: %v %v", fi, err)
	}

	if a := controlAsk(t, path, `{"op":"config.set"}`); a.Status != http.StatusBadRequest || !strings.Contains(string(a.Body), "unknown_op") {
		t.Fatalf("other op: %d %s", a.Status, a.Body)
	}
	if a := controlAsk(t, path, `not json`); a.Status != http.StatusBadRequest {
		t.Fatalf("garbage: %d %s", a.Status, a.Body)
	}
	h.writeConfig(h.acme, h.beta)
	if a := controlAsk(t, path, `{"op":"plugins.reload"}`); a.Status != http.StatusConflict || !strings.Contains(string(a.Body), "not_approved") {
		t.Fatalf("unapproved: %d %s", a.Status, a.Body)
	}
	h.approve()
	a := controlAsk(t, path, `{"op":"plugins.reload"}`)
	if a.Status != http.StatusOK || !strings.Contains(string(a.Body), `"added":["beta"]`) {
		t.Fatalf("approved: %d %s", a.Status, a.Body)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h.gw.stopControlSocket(ctx)
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("socket file left after stop: %v", err)
	}
}

func TestControlSocketPlacement(t *testing.T) {
	dir := controlDir(t)

	// A stale socket (nobody answers) is replaced.
	stale := filepath.Join(dir, "stale.sock")
	ln, err := net.Listen("unix", stale)
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	ln.Close()
	cs, err := listenControl(stale)
	if err != nil {
		t.Fatalf("stale socket not replaced: %v", err)
	}
	// One that answers is not taken over.
	if _, err := listenControl(stale); err == nil || !strings.Contains(err.Error(), "answers") {
		t.Fatalf("live socket: %v", err)
	}
	cs.ln.Close()

	// A regular file is never removed.
	plain := filepath.Join(dir, "plain.sock")
	if err := os.WriteFile(plain, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := listenControl(plain); err == nil {
		t.Fatal("a regular file was replaced")
	}
	if _, err := os.Stat(plain); err != nil {
		t.Fatal(err)
	}

	// A directory other users may write is refused.
	open := filepath.Join(dir, "open")
	if err := os.Mkdir(open, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o1777); err != nil {
		t.Fatal(err)
	}
	if _, err := listenControl(filepath.Join(open, "c.sock")); err == nil {
		t.Fatal("socket opened in a world-writable directory")
	}
	// Too long for a socket address.
	if err := ControlSocketUsable(filepath.Join(dir, strings.Repeat("x", 120))); err == nil {
		t.Fatal("over-long path accepted")
	}
}

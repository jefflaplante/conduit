package haclient

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/entities/ha"
)

// Commands need the socket: with it down, nothing is sent over REST.
func TestServiceCallNeedsSocket(t *testing.T) {
	f := newFakeHA(t)
	logs := &syncBuffer{}
	c := newTestClient(t, f, logs)
	data := map[string]any{"entity_id": "alarm_control_panel.house", "code": "4321"}
	var ce *ha.CallError
	if err := c.CallService(context.Background(), "alarm_control_panel", "alarm_disarm", data); !errors.As(err, &ce) || ce.Kind != ha.KindNetwork {
		t.Fatalf("socket down: %v", err)
	}
	if err := c.CallService(context.Background(), "light/../x", "turn_on", nil); !errors.As(err, &ce) || ce.Kind != ha.KindNotFound {
		t.Errorf("path-like domain: %v", err)
	}
	f.mu.Lock()
	n := len(f.restCalls)
	f.mu.Unlock()
	if n != 0 {
		t.Errorf("%d REST service calls", n)
	}
	if l := logs.String(); strings.Contains(l, "4321") || strings.Contains(l, testToken) {
		t.Errorf("secret in logs:\n%s", l)
	}
}

func TestNewValidation(t *testing.T) {
	if _, err := New(Options{Config: ha.Config{URL: "ftp://x", Token: "t"}}); err == nil {
		t.Error("bad url accepted")
	}
	if _, err := New(Options{Config: ha.Config{URL: "http://ha.example.com"}}); err == nil {
		t.Error("empty token accepted")
	}
	bad := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(bad, []byte("not a cert"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Options{Config: ha.Config{URL: "https://ha.example.com", Token: "t", CAFile: bad}}); err == nil {
		t.Error("CA file without a certificate accepted")
	}
	c, err := New(Options{Config: ha.Config{URL: "https://ha.example.com/base/", Token: "t"}})
	if err != nil {
		t.Fatal(err)
	}
	if c.wsURL != "wss://ha.example.com/base/api/websocket" || c.base != "https://ha.example.com/base" {
		t.Errorf("urls %q %q", c.base, c.wsURL)
	}
}

func TestNoProxyAndPlainHTTPWarning(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://proxy.example.com:3128")
	t.Setenv("HTTPS_PROXY", "http://proxy.example.com:3128")
	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	c, err := New(Options{Config: ha.Config{URL: "http://ha.example.com:8123", Token: "t"}, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	if tr := c.http.Transport.(*http.Transport); tr.Proxy != nil {
		t.Error("REST transport has a proxy func")
	}
	if c.dial.Proxy != nil {
		t.Error("WebSocket dialer has a proxy func")
	}
	if n := strings.Count(logs.String(), "unencrypted"); n != 1 || !c.Health().PlainHTTP {
		t.Errorf("plain http warning %d times, health %+v", n, c.Health())
	}
	c2, err := New(Options{Config: ha.Config{URL: "https://ha.example.com", Token: "t"}, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(logs.String(), "unencrypted") != 1 || c2.Health().PlainHTTP {
		t.Error("https warned as plain")
	}
}

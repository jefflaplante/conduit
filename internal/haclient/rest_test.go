package haclient

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"conduit/internal/entities/ha"
)

func TestRESTServiceCall(t *testing.T) {
	f := newFakeHA(t)
	logs := &syncBuffer{}
	c := newTestClient(t, f, logs)
	data := map[string]any{"entity_id": "alarm_control_panel.house", "code": "4321"}
	if err := c.CallService(context.Background(), "alarm_control_panel", "alarm_disarm", data); err != nil {
		t.Fatalf("call: %v", err)
	}
	f.mu.Lock()
	got := f.restCalls[0]
	f.mu.Unlock()
	if got.Path != "/api/services/alarm_control_panel/alarm_disarm" || got.Auth != "Bearer "+testToken ||
		!reflect.DeepEqual(got.Body, data) {
		t.Errorf("request %+v", got)
	}
	cases := []struct {
		service string
		status  int
		body    string
		kind    ha.ErrorKind
	}{
		{"alarm_disarm", 401, "401: Unauthorized", ha.KindUnauthorized},
		{"alarm_disarm", 403, "", ha.KindUnauthorized},
		{"alarm_disarm", 404, "", ha.KindNotFound},
		// The body is never read: a 400 on disarm is "rejected" whatever
		// it says, any other 400 a plain failure.
		{"alarm_disarm", 400, `{"message": "Invalid code"}`, ha.KindRejected},
		{"alarm_disarm", 400, "Service not found", ha.KindRejected},
		{"alarm_arm_away", 400, "Invalid alarm code provided", ha.KindFailed},
		{"alarm_disarm", 500, "Invalid alarm code provided", ha.KindFailed},
		{"alarm_disarm", 502, "", ha.KindUnavailable},
		{"alarm_disarm", 503, "", ha.KindUnavailable},
		{"alarm_disarm", http.StatusFound, "", ha.KindFailed},
	}
	for _, cs := range cases {
		f.mu.Lock()
		f.restStatus = func(string) (int, string) { return cs.status, cs.body }
		f.mu.Unlock()
		err := c.CallService(context.Background(), "alarm_control_panel", cs.service, data)
		var ce *ha.CallError
		if !errors.As(err, &ce) || ce.Kind != cs.kind {
			t.Errorf("%s %d %q: %v, want %s", cs.service, cs.status, cs.body, err, cs.kind)
			continue
		}
		if strings.Contains(err.Error(), "4321") || strings.Contains(err.Error(), "Invalid") {
			t.Errorf("%d: body in error: %v", cs.status, err)
		}
	}
	// Timeouts: 5 s class (shortened here) for a light, 20 s class for a lock.
	f.mu.Lock()
	f.restStatus = func(string) (int, string) { return -1, "" } // answers after 300 ms
	f.mu.Unlock()
	var ce *ha.CallError
	if err := c.CallService(context.Background(), "light", "turn_on", nil); !errors.As(err, &ce) || ce.Kind != ha.KindTimeout {
		t.Errorf("light past its timeout: %v", err)
	}
	if err := c.CallService(context.Background(), "lock", "unlock", nil); err != nil {
		t.Errorf("lock within its longer timeout: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := c.CallService(ctx, "lock", "unlock", nil); !errors.As(err, &ce) || ce.Kind != ha.KindTimeout {
		t.Errorf("caller's shorter ctx not honoured: %v", err)
	}
	if err := c.CallService(context.Background(), "light/../x", "turn_on", nil); err == nil {
		t.Error("path-like domain accepted")
	}
	f.srv.Close()
	if err := c.CallService(context.Background(), "light", "turn_on", nil); !errors.As(err, &ce) || ce.Kind != ha.KindNetwork {
		t.Errorf("closed server: %v", err)
	}
	if l := logs.String(); strings.Contains(l, "4321") || strings.Contains(l, testToken) || !strings.Contains(l, "/api/services/alarm_control_panel/alarm_disarm") {
		t.Errorf("logs:\n%s", l)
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

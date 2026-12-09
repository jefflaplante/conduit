package haclient

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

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
		status int
		body   string
		kind   ha.ErrorKind
	}{
		{401, "401: Unauthorized", ha.KindUnauthorized},
		{403, "", ha.KindUnauthorized},
		{404, "", ha.KindNotFound},
		{400, `{"message": "Invalid code"}`, ha.KindWrongCode},
		{500, "Invalid alarm code provided", ha.KindWrongCode},
		{500, "500 Internal Server Error\n\nServer got itself in trouble", ha.KindFailed},
		{400, "Arming requires a code but none was given", ha.KindFailed},
		{502, "", ha.KindUnavailable},
		{503, "", ha.KindUnavailable},
		{http.StatusFound, "", ha.KindFailed},
		{-1, "", ha.KindTimeout},
	}
	for _, cs := range cases {
		f.mu.Lock()
		f.restStatus = func(string) (int, string) { return cs.status, cs.body }
		f.mu.Unlock()
		err := c.CallService(context.Background(), "alarm_control_panel", "alarm_disarm", data)
		var ce *ha.CallError
		if !errors.As(err, &ce) || ce.Kind != cs.kind {
			t.Errorf("%d %q: %v, want %s", cs.status, cs.body, err, cs.kind)
			continue
		}
		if strings.Contains(err.Error(), "4321") || strings.Contains(err.Error(), "Invalid") {
			t.Errorf("%d: body in error: %v", cs.status, err)
		}
	}
	if err := c.CallService(context.Background(), "light/../x", "turn_on", nil); err == nil {
		t.Error("path-like domain accepted")
	}
	f.srv.Close()
	var ce *ha.CallError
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

func TestMentionsWrongCode(t *testing.T) {
	for text, want := range map[string]bool{
		"invalid_code":                              true,
		"Invalid alarm code provided":               true,
		"Incorrect code given":                      true,
		"wrong code":                                true,
		"Arming requires a code but none was given": false,
		"Invalid entity":                            false,
		"":                                          false,
	} {
		if got := mentionsWrongCode(text); got != want {
			t.Errorf("%q: %v", text, got)
		}
	}
}

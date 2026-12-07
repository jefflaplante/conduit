package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTailnetPeerAllowed(t *testing.T) {
	user := &tailnetPeer{Login: "owner@example.com", Node: "laptop"}
	tagged := &tailnetPeer{Login: "tagged-devices", Node: "phone", Tags: []string{"tag:aegis"}}

	cases := []struct {
		name   string
		peer   *tailnetPeer
		logins []string
		tags   []string
		want   bool
	}{
		{"nil peer", nil, nil, nil, false},
		{"open policy", user, nil, nil, true},
		{"login match", user, []string{"owner@example.com"}, nil, true},
		{"login match ignores case and space", user, []string{" Owner@Example.com "}, nil, true},
		{"login mismatch", user, []string{"other@example.com"}, nil, false},
		{"tag match", tagged, nil, []string{"tag:aegis"}, true},
		{"tag mismatch", tagged, nil, []string{"tag:server"}, false},
		{"tags are case-sensitive", tagged, nil, []string{"tag:Aegis"}, false},
		{"either list may match", tagged, []string{"owner@example.com"}, []string{"tag:aegis"}, true},
		{"user without tag vs tag-only policy", user, nil, []string{"tag:aegis"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tailnetPeerAllowed(tc.peer, tc.logins, tc.tags); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestTailnetGuard(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	peers := map[string]*tailnetPeer{
		"100.64.0.1:1": {Login: "owner@example.com", Node: "laptop"},
		"100.64.0.2:1": {Login: "guest@example.com", Node: "guest"},
	}
	whois := func(_ context.Context, addr string) (*tailnetPeer, error) {
		if p, ok := peers[addr]; ok {
			return p, nil
		}
		return nil, errors.New("not a tailnet peer")
	}
	var denied []string
	h := tailnetGuard(next, whois, []string{"owner@example.com"}, nil, func(addr, _ string) { denied = append(denied, addr) })

	serve := func(addr string) int {
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		req.RemoteAddr = addr
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := serve("100.64.0.1:1"); code != http.StatusNoContent {
		t.Errorf("allowed peer got %d", code)
	}
	if code := serve("100.64.0.2:1"); code != http.StatusForbidden {
		t.Errorf("disallowed peer got %d", code)
	}
	if code := serve("203.0.113.9:1"); code != http.StatusForbidden {
		t.Errorf("unidentified peer got %d", code)
	}
	if len(denied) != 2 {
		t.Errorf("denials recorded = %v", denied)
	}
}

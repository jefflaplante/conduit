package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"conduit/internal/auth"
	"conduit/internal/members"
)

func TestInviteIsExchangedForAToken(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	root := enableTestMembers(t, gw, "m_alice", "m_bob")
	ts := auth.NewTokenStorage(store.DB(), "synthetic-test-secret")
	gw.auth = &AuthService{AuthStorage: ts}
	post := func(body string) (int, map[string]string) {
		t.Helper()
		rec := httptest.NewRecorder()
		gw.handleInvite(rec, httptest.NewRequest(http.MethodPost, "/api/invite", strings.NewReader(body)))
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Error("may be cached")
		}
		var out map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s: %v", rec.Body, err)
		}
		return rec.Code, out
	}
	invite := func(id string, life time.Duration) string {
		t.Helper()
		code, _, err := members.NewInvite(root, id, time.Hour, life, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return `{"code":"` + code + `"}`
	}

	body := invite("m_alice", time.Hour)
	status, out := post(body)
	if status != http.StatusOK || out["principal"] != "m_alice" || out["name"] != "Test m_alice" || out["expires_at"] == "" {
		t.Fatalf("%d %v", status, out)
	}
	info, err := ts.ValidateToken(out["token"])
	if err != nil || info.ClientName != "m_alice" || auth.TokenPrincipal(info.Metadata).ID != "m_alice" || info.ExpiresAt == nil {
		t.Errorf("the token: %+v %v", info, err)
	}
	unknown, _ := post(`{"code":"abc"}`)
	again, said := post(body)
	if unknown != http.StatusUnauthorized || again != http.StatusUnauthorized || said["token"] != "" || said["code"] != "invalid_invite" {
		t.Errorf("unknown %d, again %d %v", unknown, again, said)
	}
	for _, bad := range []string{``, `{}`, `[]`, `{"code":"` + strings.Repeat("x", 65) + `"}`} {
		if status, _ := post(bad); status != http.StatusBadRequest {
			t.Errorf("%q: %d", bad, status)
		}
	}

	// Disabled since the link was made: refused, and it stays used up.
	body = invite("m_bob", 0)
	setMemberDisabled(t, root, "m_bob")
	if status, out := post(body); status != http.StatusUnauthorized || out["token"] != "" {
		t.Errorf("a disabled member: %d %v", status, out)
	}
	if list, err := ts.ListTokens("", true); err != nil || len(list) != 1 {
		t.Errorf("%d tokens, %v", len(list), err)
	}
	evs, err := members.ReadAudit(root+"/logs/"+members.AuditFile, "m_alice")
	if err != nil || len(evs) != 1 || evs[0].Event != members.EventInvite {
		t.Errorf("audit %+v %v", evs, err)
	}
}

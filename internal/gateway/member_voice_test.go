package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"conduit/internal/middleware"
	"conduit/internal/protocol"
)

func TestMemberVoice(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	root := enableTestMembers(t, gw, "m_ana", "m_bob")
	features := func(member string) *protocol.GatewayFeatures {
		info := &protocol.GatewayInfo{}
		gw.describePrincipal(newMemberWSClient("c", member), info)
		return info.Features
	}
	if features("m_ana").Voice {
		t.Fatal("voice offered without a speech model")
	}
	gw.synthesizer = &slowSynthesizer{}
	if !features("m_ana").Voice {
		t.Fatal("voice not offered")
	}

	defer func(d time.Duration) { memberVoiceWait = d }(memberVoiceWait)
	memberVoiceWait = 20 * time.Millisecond
	started, release := make(chan struct{}, 8), make(chan struct{})
	h := gw.voiceAccess(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		started <- struct{}{}
		<-release
	}))
	ask := func(meta map[string]string) int {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/api/voice/speak", nil)
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), middleware.AuthContextKey, &middleware.AuthInfo{Metadata: meta})))
		return w.Code
	}
	member := func(id string) map[string]string { return map[string]string{"role": "member", "principal": id} }

	// Two of Ana's run; her third is refused, Bob and the owner are not
	// held up by them.
	done := make(chan int, 8)
	for _, who := range []map[string]string{member("m_ana"), member("m_ana")} {
		go func() { done <- ask(who) }()
		<-started
	}
	if code := ask(member("m_ana")); code != http.StatusTooManyRequests {
		t.Fatalf("third: %d", code)
	}
	for _, who := range []map[string]string{member("m_bob"), {"role": "owner"}} {
		go func() { done <- ask(who) }()
		<-started
	}
	close(release)
	for i := 0; i < 4; i++ {
		if code := <-done; code != http.StatusOK {
			t.Fatalf("answered %d", code)
		}
	}
	if code := ask(member("m_ana")); code != http.StatusOK {
		t.Fatalf("a slot was not given back: %d", code)
	}

	setMemberDisabled(t, root, "m_ana")
	for _, who := range []map[string]string{member("m_ana"), member("m_nobody"), member("nonsense"), {"role": "member"}, {"role": "automation"}} {
		if code := ask(who); code != http.StatusForbidden {
			t.Errorf("%v: %d", who, code)
		}
	}
}

package gateway

import (
	"net/http"
	"sync"
	"time"

	"conduit/internal/auth"
	"conduit/internal/middleware"
	"conduit/internal/principal"
)

// Members' voice (docs/household-setup.md "Voice"). A member's app may use
// the gateway's speech models like the owner's. Nothing is kept or logged
// of what is said (rich_client_voice.go).

// memberVoiceSlots is how many voice requests of one member run at once,
// so one person's long reply does not hold the speech server. A further
// request waits up to memberVoiceWait (a variable for tests).
const memberVoiceSlots = 2

var memberVoiceWait = 20 * time.Second

// voiceSlots counts running voice requests by member id.
type voiceSlots struct {
	mu sync.Mutex
	by map[string]chan struct{}
}

func (v *voiceSlots) of(id string) chan struct{} {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.by == nil {
		v.by = map[string]chan struct{}{}
	}
	if v.by[id] == nil {
		v.by[id] = make(chan struct{}, memberVoiceSlots)
	}
	return v.by[id]
}

// voiceFor reports whether member p may use the gateway's voice: active,
// not a guest, and there is a speech model.
func (g *Gateway) voiceFor(p principal.Principal) bool {
	return p.IsMember() && (g.transcriber != nil || g.synthesizer != nil) && g.ownDevices(p)
}

// voiceAccess lets the owner's and members' tokens through to h.
func (g *Gateway) voiceAccess(h http.Handler) http.Handler {
	owner := g.requireOwnerRole(h)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p principal.Principal
		if info := middleware.GetAuthInfo(r.Context()); info != nil {
			p = auth.TokenPrincipal(info.Metadata)
		}
		if !p.IsMember() {
			owner.ServeHTTP(w, r)
			return
		}
		if !g.voiceFor(p) {
			writeJSONError(w, http.StatusForbidden, "this account cannot use the gateway's voice")
			return
		}
		slot := g.voiceSlots.of(p.ID)
		wait := time.NewTimer(memberVoiceWait)
		defer wait.Stop()
		select {
		case slot <- struct{}{}:
			defer func() { <-slot }()
		case <-wait.C:
			writeJSONError(w, http.StatusTooManyRequests, "voice is busy; try again")
			return
		case <-r.Context().Done():
			return
		}
		h.ServeHTTP(w, r)
	})
}

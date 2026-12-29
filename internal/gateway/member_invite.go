package gateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"conduit/internal/auth"
	"conduit/internal/members"
)

// inviteBodyMax bounds POST /api/invite.
const inviteBodyMax = 4 << 10

// handleInvite exchanges the code of a member's invite for their token
// (docs/rich-client.md "Invites"). It is the one endpoint that takes no
// token: the code, 128 random bits good once, is what lets a device in. A
// refusal is a 401, which counts against the address like a wrong token.
func (g *Gateway) handleInvite(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var in struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Code == "" || len(in.Code) > 64 {
		writeJSONError(w, http.StatusBadRequest, "the body must be {\"code\": \"…\"}")
		return
	}
	if g.auth == nil || g.auth.AuthStorage == nil || g.members == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "this server takes no invites")
		return
	}
	refuse := func(why error) {
		g.logger.Warn("invite refused", "component", "members", "error", why)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"code": "invalid_invite",
			"error": "This invite has been used or has expired. Ask for a new one."})
	}
	inv, err := g.members.TakeInvite(in.Code, time.Now())
	if err != nil {
		if errors.Is(err, members.ErrInvite) {
			refuse(err)
			return
		}
		g.logger.Error("invite could not be read", "component", "members", "error", err)
		writeJSONError(w, http.StatusInternalServerError, "the invite could not be read; ask for a new one")
		return
	}
	// The registry decides again: the member may be gone since.
	m, err := g.members.Check(inv.Principal)
	if err != nil {
		refuse(err)
		return
	}
	var expires *time.Time
	if inv.TokenLifetime > 0 {
		at := time.Now().Add(inv.TokenLifetime)
		expires = &at
	}
	tok, err := auth.MintMemberToken(g.auth.AuthStorage, m.ID, expires)
	if err != nil {
		g.logger.Error("invite: no token", "component", "members", "principal", m.ID, "error", err)
		writeJSONError(w, http.StatusInternalServerError, "no token could be made; ask for a new invite")
		return
	}
	g.logger.Info("invite used", "component", "members", "principal", m.ID, "token_id", tok.TokenID)
	g.auditMember(members.Event{Event: members.EventInvite, Principal: m.ID, Action: "used", OK: members.Bool(true)})
	out := map[string]any{"token": tok.Token, "principal": m.ID, "name": m.DisplayName}
	if tok.ExpiresAt != nil {
		out["expires_at"] = tok.ExpiresAt.UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, out)
}

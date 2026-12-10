package gateway

import (
	"net/http"

	"conduit/internal/auth"
	"conduit/internal/middleware"
	"conduit/internal/principal"
)

// requireOwnerRole lets only owner-role tokens through (conduit-25lt.1). It
// runs after the auth middleware: endpoints that expose the owner's data
// (the full system prompt, the Brain graph, vector search over sessions and
// memory, diagnostics) must not be readable with an automation token.
//
// A request with no auth info reached here on a path the auth middleware is
// configured to skip (e.g. public diagnostics); that config decision stands.
func (g *Gateway) requireOwnerRole(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := middleware.GetAuthInfo(r.Context())
		if info != nil {
			if role, _ := auth.TokenRole(info.Metadata); !auth.RolePrincipal(role).IsOwner() {
				g.logger.Warn("owner-only endpoint denied", "path", r.URL.Path, "client", info.ClientName, "role", role)
				writeJSONError(w, http.StatusForbidden, "this endpoint requires an owner-role token")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// httpTestUserID resolves the user /api/test/message acts as, by the same
// rule as wsUserID: owners (and requests on a path the auth middleware
// skips) may name any user, defaulting to "test_user"; any other token is
// pinned to its client name, so it cannot run full-tool turns as the owner.
// ok is false when a non-owner names someone else.
func httpTestUserID(info *middleware.AuthInfo, requested string) (userID string, ok bool) {
	if info != nil {
		if role, _ := auth.TokenRole(info.Metadata); role != auth.RoleOwner {
			if requested == "" || requested == info.ClientName {
				return info.ClientName, true
			}
			return "", false
		}
	}
	if requested == "" {
		return "test_user", true
	}
	return requested, true
}

// httpPrincipal is who a turn started over HTTP (/api/test/message) acts
// for: the token's principal, or the owner on a path the auth middleware
// skips (no auth info), matching httpTestUserID.
func httpPrincipal(info *middleware.AuthInfo) principal.Principal {
	if info == nil {
		return principal.Owner
	}
	return auth.TokenPrincipal(info.Metadata)
}

// ownerWhenMembers requires an owner-role token once the install has
// members (or an unreadable registry), and changes nothing before that
// (multi-user phase 1).
func (g *Gateway) ownerWhenMembers(next http.Handler) http.Handler {
	owner := g.requireOwnerRole(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g.hasMembers() {
			owner.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// refuseMemberTokens refuses member-role tokens (multi-user phase 1).
func (g *Gateway) refuseMemberTokens(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if info := middleware.GetAuthInfo(r.Context()); info != nil {
			if role, _ := auth.TokenRole(info.Metadata); role == auth.RoleMember {
				g.logger.Warn("endpoint denied to a member token", "path", r.URL.Path, "client", info.ClientName)
				writeJSONError(w, http.StatusForbidden, "this endpoint is not available to member tokens")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

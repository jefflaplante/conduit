package gateway

import (
	"context"
	"net/http"
	"strings"
)

// tailnetPeer is what the tailnet says about the machine on the other end
// of a connection.
type tailnetPeer struct {
	Login string   // owner's login name; empty or "tagged-devices" for tagged nodes
	Node  string   // node name, for logs
	Tags  []string // ACL tags, e.g. "tag:aegis"
}

// tailnetWhoIs resolves a connection's remote address to its peer.
type tailnetWhoIs func(ctx context.Context, remoteAddr string) (*tailnetPeer, error)

// tailnetPeerAllowed applies tailnet.allowed_logins / allowed_tags. With
// both empty every peer the tailnet's own ACLs let through is accepted.
// Otherwise the peer must match at least one entry. Logins compare
// case-insensitively; tags compare exactly.
func tailnetPeerAllowed(peer *tailnetPeer, allowedLogins, allowedTags []string) bool {
	if peer == nil {
		return false
	}
	if len(allowedLogins) == 0 && len(allowedTags) == 0 {
		return true
	}
	if peer.Login != "" {
		for _, l := range allowedLogins {
			if strings.EqualFold(strings.TrimSpace(l), peer.Login) {
				return true
			}
		}
	}
	for _, want := range allowedTags {
		for _, have := range peer.Tags {
			if want == have {
				return true
			}
		}
	}
	return false
}

// tailnetGuard admits only identified, allowed tailnet peers. It runs in
// front of the normal handler chain, so token auth and rate limits still
// apply afterwards: the tailnet identity is an extra gate, never a
// replacement for the token. A failed lookup is a refusal.
func tailnetGuard(next http.Handler, whois tailnetWhoIs, allowedLogins, allowedTags []string, onDeny func(remoteAddr, reason string)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, err := whois(r.Context(), r.RemoteAddr)
		if err != nil || peer == nil {
			if onDeny != nil {
				onDeny(r.RemoteAddr, "unidentified peer")
			}
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		if !tailnetPeerAllowed(peer, allowedLogins, allowedTags) {
			if onDeny != nil {
				onDeny(r.RemoteAddr, "peer not in tailnet.allowed_logins/allowed_tags: "+peer.Node)
			}
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

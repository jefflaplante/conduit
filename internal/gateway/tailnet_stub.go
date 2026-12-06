//go:build !with_tailnet

package gateway

import (
	"context"
	"errors"
	"net/http"
)

// startTailnet is the default-build stand-in: the embedded Tailscale node
// is compiled only with the with_tailnet build tag, so the default binary
// does not carry the dependency. Asking for it without the tag is a
// startup error rather than a silent no-op, because an operator who set
// tailnet.enabled expects the gateway to be reachable there (and, with
// tailnet.only, nowhere else).
func (g *Gateway) startTailnet(_ context.Context, _ http.Handler) (func(), error) {
	if g.config.Tailnet.Enabled {
		return nil, errors.New("tailnet.enabled is set but this binary was built without the with_tailnet tag")
	}
	return func() {}, nil
}

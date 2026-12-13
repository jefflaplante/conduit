//go:build !with_unifi

package camera

import "context"

// Available reports whether the live relay is compiled in.
const Available = false

func startRelay(context.Context, string, relayOptions) (relay, error) {
	return nil, ErrNotBuilt
}

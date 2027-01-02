package config

import (
	"net/netip"
	"strings"
)

// LANConfig says what rich clients are told about reaching the gateway on
// the local network, for when both are on the same one and the tailnet is
// not needed (docs/rich-client.md, "Local network route"). It opens no
// listener: what is offered is the plain listener when it is off loopback
// and the HTTPS listener when tls.enabled.
type LANConfig struct {
	// Enabled is true when left out. false tells clients nothing and turns
	// POST /api/identity off.
	Enabled *bool `json:"enabled,omitempty"`
	// Addresses are the IP addresses or host names to offer instead of the
	// private addresses found on this machine's network interfaces, without
	// scheme or port. Needed when clients reach the gateway at another
	// address than its own, as in a container.
	Addresses []string `json:"addresses,omitempty"`
}

// IsEnabled reports whether clients are told about the local network.
func (c *LANConfig) IsEnabled() bool { return c.Enabled == nil || *c.Enabled }

// maxLANAddresses bounds lan.addresses: a client tries them in turn.
const maxLANAddresses = 8

// PlainOnNetwork reports whether the unencrypted listener accepts clients
// from other machines.
func (c *Config) PlainOnNetwork() bool {
	return !strings.HasPrefix(c.HTTPListenAddr(), "127.0.0.1:")
}

// validateLAN refuses addresses no other machine can use, and ones with a
// scheme or port, which would end up in a broken URL.
func validateLAN(me *multiError, c LANConfig) {
	if len(c.Addresses) > maxLANAddresses {
		me.add("lan.addresses has %d entries: use at most %d", len(c.Addresses), maxLANAddresses)
	}
	for _, a := range c.Addresses {
		if ip, err := netip.ParseAddr(a); err == nil {
			ip = ip.Unmap()
			if ip.Zone() != "" || ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsMulticast() {
				me.add("lan.addresses: %q is not an address other machines can connect to", a)
			}
			continue
		}
		if !isHostName(a) || strings.EqualFold(a, "localhost") {
			me.add("lan.addresses: %q is not an IP address or host name (leave out the scheme and the port)", a)
		}
	}
}

// isHostName reports whether s is made of DNS labels.
func isHostName(s string) bool {
	if s == "" || len(s) > 253 {
		return false
	}
	for _, label := range strings.Split(s, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_' {
				return false
			}
		}
	}
	return true
}

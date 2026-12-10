package httpsafe

import (
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// Deny lists for fetches made for someone who must not reach the host's
// networks (a household member, multi-user design 5.3).
//
// HostPrefixes covers the machine's own interface networks: its LAN
// segments by any address, including global IPv6 /64s, and every address
// the gateway listens on (a wildcard listener listens on exactly these).
// What it cannot see is hairpin NAT: the home router's public IPv4
// forwarding back to this host. Name that address (or host name) in a deny
// list (config tools.web.member_deny) to close it.

func (p Policy) checkDenied(ip netip.Addr) error {
	for _, pr := range p.DenyPrefixes {
		if pr.Contains(ip) {
			return fmt.Errorf("%w: %s is in a denied network", ErrBlockedAddress, ip)
		}
	}
	if p.LocalPrefixes != nil {
		for _, pr := range p.LocalPrefixes() {
			if pr.Contains(ip) {
				return fmt.Errorf("%w: %s is on one of this host's networks", ErrBlockedAddress, ip)
			}
		}
	}
	return nil
}

func (p Policy) checkHost(host string) error {
	h := strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	for _, d := range p.DenyHosts {
		d = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(d), "."))
		if d == "" {
			continue
		}
		if h == d || (strings.HasPrefix(d, ".") && (strings.HasSuffix(h, d) || h == d[1:])) {
			return fmt.Errorf("%w: host %s is denied", ErrBlockedAddress, host)
		}
	}
	return nil
}

// ParseDenyList splits deny entries into networks (CIDRs and IP literals)
// and host names. An entry that is neither is returned in bad.
func ParseDenyList(entries []string) (prefixes []netip.Prefix, hosts []string, bad []string) {
	for _, e := range entries {
		e = strings.TrimSpace(e)
		switch {
		case e == "":
		case strings.Contains(e, "/"):
			if pr, err := netip.ParsePrefix(e); err == nil {
				prefixes = append(prefixes, pr.Masked())
			} else {
				bad = append(bad, e)
			}
		default:
			if a, err := netip.ParseAddr(e); err == nil {
				a = a.Unmap()
				prefixes = append(prefixes, netip.PrefixFrom(a, a.BitLen()))
			} else if validHostName(e) {
				hosts = append(hosts, e)
			} else {
				bad = append(bad, e)
			}
		}
	}
	return prefixes, hosts, bad
}

func validHostName(s string) bool {
	s = strings.TrimPrefix(s, ".")
	if s == "" || len(s) > 253 {
		return false
	}
	// Only digits and dots is a mistyped IP address, not a host name.
	if strings.Trim(s, "0123456789.") == "" {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '.') {
			return false
		}
	}
	return true
}

// interfacePrefixes widens interface addresses to the networks they sit
// in: IPv6 to at least the /64 (a global /128 still means its /64 is
// local), and every other address to its interface mask.
func interfacePrefixes(addrs []net.Addr) []netip.Prefix {
	var out []netip.Prefix
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip, ok := netip.AddrFromSlice(ipn.IP)
		if !ok {
			continue
		}
		ip = ip.Unmap()
		ones, _ := ipn.Mask.Size()
		if ip.Is4() && ones > 32 {
			ones -= 96
		}
		if ip.Is6() && ones > 64 {
			ones = 64
		}
		if pr, err := ip.Prefix(ones); err == nil {
			out = append(out, pr)
		}
	}
	return out
}

// hostPrefixCache refreshes the interface list at most every 30 s (DHCP and
// router advertisements change it while the gateway runs).
var hostPrefixCache struct {
	mu       sync.Mutex
	at       time.Time
	prefixes []netip.Prefix
}

// interfaceAddrs is net.InterfaceAddrs, replaceable in tests.
var interfaceAddrs = net.InterfaceAddrs

// HostPrefixes returns this host's interface networks (see the file
// comment). On error it returns the last list it had.
func HostPrefixes() []netip.Prefix {
	c := &hostPrefixCache
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.prefixes != nil && time.Since(c.at) < 30*time.Second {
		return c.prefixes
	}
	addrs, err := interfaceAddrs()
	if err != nil {
		return c.prefixes
	}
	c.prefixes = interfacePrefixes(addrs)
	c.at = time.Now()
	return c.prefixes
}

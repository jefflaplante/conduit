package httpsafe

import (
	"errors"
	"net"
	"net/netip"
	"testing"
)

func mustCIDR(t *testing.T, s string) *net.IPNet {
	t.Helper()
	ip, n, err := net.ParseCIDR(s)
	if err != nil {
		t.Fatal(err)
	}
	n.IP = ip
	return n
}

// M5: a member policy blocks every address in the host's own interface
// networks (synthetic: a public IPv4 /24 and a global IPv6 /128 widened to
// its /64) and in the configured deny lists, whatever AllowedHosts says.
func TestMemberDenyLists(t *testing.T) {
	addrs := []net.Addr{
		mustCIDR(t, "203.0.113.7/24"),
		mustCIDR(t, "2001:db8:aa:bb::5/128"),
	}
	prefixes, hosts, bad := ParseDenyList([]string{"198.51.100.9", "192.0.2.0/28", ".home.example", "router.example", "not a host!"})
	if len(bad) != 1 || len(prefixes) != 2 || len(hosts) != 2 {
		t.Fatalf("parse: %v %v %v", prefixes, hosts, bad)
	}
	p := Policy{BlockPrivate: true, AllowedHosts: []string{"203.0.113.9:*"}, DenyPrefixes: prefixes, DenyHosts: hosts,
		LocalPrefixes: func() []netip.Prefix { return interfacePrefixes(addrs) }}
	for _, ip := range []string{"203.0.113.9", "203.0.113.200", "2001:db8:aa:bb::1", "2001:db8:aa:bb:ffff::9",
		"198.51.100.9", "192.0.2.3", "::ffff:203.0.113.1"} {
		if err := p.Check(netip.MustParseAddr(ip), 443); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("%s allowed", ip)
		}
	}
	for _, ip := range []string{"203.0.114.1", "2001:db8:aa:bc::1", "198.51.100.10", "192.0.2.16"} {
		if err := p.Check(netip.MustParseAddr(ip), 443); err != nil {
			t.Errorf("%s blocked: %v", ip, err)
		}
	}
	for _, h := range []string{"router.example", "ROUTER.example.", "nas.home.example", "home.example"} {
		if err := p.checkHost(h); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("host %s allowed", h)
		}
	}
	if err := p.checkHost("example.org"); err != nil {
		t.Errorf("example.org blocked: %v", err)
	}
}

func TestHostPrefixesUsesInterfaces(t *testing.T) {
	old := interfaceAddrs
	t.Cleanup(func() {
		interfaceAddrs = old
		hostPrefixCache.prefixes = nil
	})
	hostPrefixCache.prefixes = nil
	interfaceAddrs = func() ([]net.Addr, error) { return []net.Addr{mustCIDR(t, "10.9.8.7/16")}, nil }
	got := HostPrefixes()
	if len(got) != 1 || got[0] != netip.MustParsePrefix("10.9.0.0/16") {
		t.Fatalf("HostPrefixes = %v", got)
	}
}

// A digits-and-dots entry that is not an IP address is a typo, not a host.
func TestParseDenyList_MistypedIPIsBad(t *testing.T) {
	_, hosts, bad := ParseDenyList([]string{"203.0.113.300", "1.2.3", "router.example"})
	if len(bad) != 2 || len(hosts) != 1 {
		t.Fatalf("hosts %v bad %v", hosts, bad)
	}
}

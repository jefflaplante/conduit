package gateway

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"conduit/internal/protocol"
	"conduit/internal/tlscert"
)

// The local network route (docs/rich-client.md, "Local network route"): a
// client that reaches the gateway through a tailnet learns in gateway_info
// where it is on the local network, and asks it there to prove who it is
// before it sends a token. The proof is a signature over the client's own
// nonce, by a key only this install has.

// identityKeyPurpose derives the seed of the identity key from the token
// secret, as gatewayIDPurpose does gateway_id: the same at every start, and
// replaced with the secret.
const identityKeyPurpose = "gateway-identity-key.v1"

// identityBodyMax bounds POST /api/identity.
const identityBodyMax = 256

// maxLANHosts bounds the hosts offered per listener.
const maxLANHosts = 8

// identityKey is this install's signing key, nil without a token secret.
func (g *Gateway) identityKey() ed25519.PrivateKey {
	if g.auth == nil {
		return nil
	}
	seed := g.auth.AuthStorage.DeriveKey(identityKeyPurpose)
	if len(seed) != ed25519.SeedSize {
		return nil
	}
	return ed25519.NewKeyFromSeed(seed)
}

// handleIdentity signs the caller's nonce. It takes no token, so it signs
// only the fixed message of protocol.IdentityMessage around exactly 32
// bytes, and says nothing but the gateway's id.
func (g *Gateway) handleIdentity(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	key, id := g.identityKey(), g.gatewayID()
	if key == nil || id == "" || !g.config.LAN.IsEnabled() {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var in struct {
		Nonce string `json:"nonce"`
	}
	err := json.NewDecoder(r.Body).Decode(&in)
	nonce, hexErr := hex.DecodeString(in.Nonce)
	if err != nil || hexErr != nil || len(nonce) != protocol.IdentityNonceSize {
		writeJSONError(w, http.StatusBadRequest, "the body must be {\"nonce\": \"<64 hex digits>\"}")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"gateway_id": id,
		"signature":  hex.EncodeToString(ed25519.Sign(key, protocol.IdentityMessage(id, nonce))),
	})
}

// lanInfo is gateway_info.lan for client, nil when it is told nothing.
func (g *Gateway) lanInfo(client *Client) *protocol.LANInfo {
	if !client.Owner && !client.TurnPrincipal().IsMember() {
		return nil // an automation token's connection
	}
	key := g.identityKey()
	if key == nil || !g.config.LAN.IsEnabled() {
		return nil
	}
	return &protocol.LANInfo{
		IdentityKey: hex.EncodeToString(key.Public().(ed25519.PublicKey)),
		URLs:        g.lanURLs(privateInterfaceAddrs),
	}
}

// lanURLs lists where the listeners can be reached from the local network,
// https first. addrs finds this machine's addresses.
func (g *Gateway) lanURLs(addrs func() []string) []protocol.LANURL {
	out := []protocol.LANURL{}
	cfg := g.config
	hosts := slices.Clone(cfg.LAN.Addresses)
	configured := len(hosts) > 0
	if !configured {
		hosts = addrs()
	}
	if source := g.lanTLS.Load(); cfg.TLS.Enabled && source != nil {
		names, pin := hosts, ""
		if leaf := sourceLeaf(source); leaf != nil && tlscert.IsSelfSigned(leaf) {
			pin = tlscert.Fingerprint(leaf.Raw)
		} else {
			// Trusted through its authority, so only the names on the
			// certificate will do: an address is rarely one of them.
			names = certifiedHosts(source, cfg.TLS.ACME.Domains, hosts, configured)
		}
		for _, h := range firstHosts(names) {
			out = append(out, protocol.LANURL{URL: baseURL("https", h, cfg.TLS.ListenPort()), Fingerprint: pin})
		}
	}
	if cfg.PlainOnNetwork() {
		for _, h := range firstHosts(hosts) {
			out = append(out, protocol.LANURL{URL: baseURL("http", h, cfg.Port)})
		}
	}
	return out
}

// sourceLeaf is the certificate source serves now, nil when it has none to
// show (ACME).
func sourceLeaf(source *tlscert.Source) *x509.Certificate {
	if source.Leaf == nil {
		return nil
	}
	return source.Leaf()
}

// certifiedHosts are the hosts a client can reach over HTTPS with a
// certificate it trusts through an authority: those of hosts that are on
// it, and, unless the owner configured hosts, the other names it carries.
func certifiedHosts(source *tlscert.Source, domains, hosts []string, configured bool) []string {
	leaf := sourceLeaf(source)
	if leaf == nil { // ACME: the configured domains are what it is issued for
		if !configured {
			return slices.Clone(domains)
		}
		return slices.DeleteFunc(slices.Clone(hosts), func(h string) bool {
			return !slices.ContainsFunc(domains, func(d string) bool { return strings.EqualFold(d, h) })
		})
	}
	if !configured {
		for _, n := range leaf.DNSNames {
			if !strings.Contains(n, "*") && !strings.EqualFold(n, "localhost") {
				hosts = append(hosts, n)
			}
		}
	}
	return slices.DeleteFunc(slices.Clone(hosts), func(h string) bool { return leaf.VerifyHostname(h) != nil })
}

func firstHosts(hosts []string) []string { return hosts[:min(len(hosts), maxLANHosts)] }

func baseURL(scheme, host string, port int) string {
	return scheme + "://" + net.JoinHostPort(host, strconv.Itoa(port))
}

// privateInterfaceAddrs are the addresses other machines on the local
// network may reach this one at.
func privateInterfaceAddrs() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var found []netip.Addr
	for _, i := range ifaces {
		if !lanInterface(i.Name, i.Flags) {
			continue
		}
		addrs, err := i.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if p, err := netip.ParsePrefix(a.String()); err == nil && lanAddr(p.Addr()) {
				found = append(found, p.Addr().Unmap())
			}
		}
	}
	// IPv4 first: an IPv6 one may be a temporary address.
	slices.SortStableFunc(found, func(a, b netip.Addr) int { return a.BitLen() - b.BitLen() })
	out := make([]string, 0, len(found))
	for _, a := range slices.Compact(found) {
		out = append(out, a.String())
	}
	return out
}

// virtualInterfaces start the names of interfaces that lead to containers,
// virtual machines and tunnels. "br0" and the like are left in: a bridge a
// host made for itself is often its way to the network.
var virtualInterfaces = []string{
	"docker", "br-", "veth", "virbr", "vnet", "podman", "cni", "flannel", "cali", "cilium", "lxc", "lxdbr", "incusbr",
	"kube", "nodelocaldns", "vmnet", "vboxnet", "vmenet", "bridge10", "tailscale", "utun", "tun", "tap", "wg", "zt",
	"ppp", "ipsec", "awdl", "llw", "dummy",
}

// lanInterface reports whether an interface may lead to the local network.
func lanInterface(name string, flags net.Flags) bool {
	if flags&net.FlagUp == 0 || flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 {
		return false
	}
	name = strings.ToLower(name)
	return !slices.ContainsFunc(virtualInterfaces, func(p string) bool { return strings.HasPrefix(name, p) })
}

// tailscaleULA is the range of every tailnet's IPv6 addresses. Its IPv4
// range, 100.64.0.0/10, is not private in netip's sense.
var tailscaleULA = netip.MustParsePrefix("fd7a:115c:a1e0::/48")

// lanAddr reports whether ip is an address on a private network (RFC 1918
// or an IPv6 unique local address) and not a tailnet's.
func lanAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsPrivate() && !tailscaleULA.Contains(ip)
}

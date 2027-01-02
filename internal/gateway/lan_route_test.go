package gateway

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"conduit/internal/auth"
	"conduit/internal/config"
	"conduit/internal/middleware"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/tlscert"
)

func lanTestGateway(secret string) *Gateway {
	return &Gateway{config: &config.Config{Port: 19999}, auth: &AuthService{AuthStorage: auth.NewTokenStorage(nil, secret)}}
}

func askIdentity(g *Gateway, method, body string) (int, map[string]string) {
	rec := httptest.NewRecorder()
	h := limitRequestBody(http.HandlerFunc(g.handleIdentity), identityBodyMax)
	h.ServeHTTP(rec, httptest.NewRequest(method, "/api/identity", strings.NewReader(body)))
	var out map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestIdentityIsProvenForTheCallersNonce(t *testing.T) {
	g := lanTestGateway("synthetic-test-secret")
	nonce := bytes.Repeat([]byte{7}, 32)
	status, out := askIdentity(g, http.MethodPost, `{"nonce":"`+hex.EncodeToString(nonce)+`"}`)
	if status != http.StatusOK || len(out) != 2 || out["gateway_id"] != g.gatewayID() {
		t.Fatalf("%d %v", status, out)
	}
	pub, _ := hex.DecodeString(g.lanInfo(&Client{Owner: true}).IdentityKey)
	sig, _ := hex.DecodeString(out["signature"])
	// Spelled out: this is what clients build.
	msg := append([]byte("conduit-gateway-identity.v1\x00"+out["gateway_id"]+"\x00"), nonce...)
	if !ed25519.Verify(pub, msg, sig) {
		t.Fatal("the signature does not verify")
	}
	if ed25519.Verify(pub, nonce, sig) {
		t.Fatal("the bare nonce was signed")
	}
	// Another nonce, and another install, give other answers.
	other := bytes.Repeat([]byte{8}, 32)
	_, again := askIdentity(g, http.MethodPost, `{"nonce":"`+hex.EncodeToString(other)+`"}`)
	_, stranger := askIdentity(lanTestGateway("another-secret"), http.MethodPost, `{"nonce":"`+hex.EncodeToString(nonce)+`"}`)
	strangerSig, _ := hex.DecodeString(stranger["signature"])
	if again["signature"] == out["signature"] || ed25519.Verify(pub, msg, strangerSig) {
		t.Error("an answer can stand for another")
	}
}

func TestIdentityRefusesEverythingElse(t *testing.T) {
	g := lanTestGateway("synthetic-test-secret")
	h64 := strings.Repeat("ab", 32)
	for _, bad := range []string{``, `{}`, `[]`, `{"nonce":""}`, `{"nonce":"` + h64[:62] + `"}`, `{"nonce":"` + h64 + `ab"}`,
		`{"nonce":"` + strings.Repeat("z", 64) + `"}`, `{"nonce":7}`, `{"pad":"` + strings.Repeat("x", 400) + `","nonce":"` + h64 + `"}`} {
		if status, out := askIdentity(g, http.MethodPost, bad); status != http.StatusBadRequest || out["signature"] != "" {
			t.Errorf("%q: %d %v", bad, status, out)
		}
	}
	good := `{"nonce":"` + h64 + `"}`
	if status, _ := askIdentity(g, http.MethodGet, good); status != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", status)
	}
	off := false
	g.config.LAN.Enabled = &off
	if status, _ := askIdentity(g, http.MethodPost, good); status != http.StatusNotFound {
		t.Errorf("turned off: %d", status)
	}
	// No secret, no feature, and no panic.
	for _, bare := range []*Gateway{{config: &config.Config{}}, lanTestGateway("")} {
		if status, _ := askIdentity(bare, http.MethodPost, good); status != http.StatusNotFound {
			t.Errorf("no key: %d", status)
		}
		if bare.lanInfo(&Client{Owner: true}) != nil {
			t.Error("no key, but a lan object")
		}
	}
}

func TestIdentityNeedsNoTokenAndIsRateLimited(t *testing.T) {
	g := lanTestGateway("synthetic-test-secret")
	limits := middleware.RateLimitConfig{Enabled: true}
	limits.Anonymous.WindowSeconds, limits.Anonymous.MaxRequests = 60, 5
	limits.Authenticated.WindowSeconds, limits.Authenticated.MaxRequests = 60, 20
	rl := middleware.NewRateLimitMiddleware(middleware.RateLimitMiddlewareConfig{Config: limits})
	defer rl.Stop()
	h := rl.WrapPreAuth(limitRequestBody(http.HandlerFunc(g.handleIdentity), identityBodyMax))
	body, limited := `{"nonce":"`+strings.Repeat("ab", 32)+`"}`, false
	for range 50 {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/identity", strings.NewReader(body)))
		if limited = rec.Code == http.StatusTooManyRequests; limited {
			break
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
	}
	if !limited {
		t.Error("never limited")
	}
}

func TestLANInfoIsForOwnersAndMembersOnly(t *testing.T) {
	g := lanTestGateway("synthetic-test-secret")
	g.config.LAN.Addresses = []string{"192.0.2.10"}
	if g.lanInfo(&Client{}) != nil {
		t.Error("sent to an automation token's connection")
	}
	alice, err := principal.Member("m_alice")
	if err != nil {
		t.Fatal(err)
	}
	member := &Client{principal: alice}
	if info := g.lanInfo(member); info == nil || len(info.URLs) != 1 {
		t.Errorf("a member: %+v", info)
	}
	off := false
	g.config.LAN.Enabled = &off
	if g.lanInfo(&Client{Owner: true}) != nil {
		t.Error("sent although turned off")
	}
	raw, _ := json.Marshal(protocol.GatewayInfo{})
	if strings.Contains(string(raw), `"lan"`) {
		t.Error("an absent lan object is on the wire")
	}
}

func TestLANURLsFollowTheListeners(t *testing.T) {
	g := lanTestGateway("synthetic-test-secret")
	found := func() []string { return []string{"192.0.2.10", "2001:db8::10"} }
	urls := func() string {
		var out []string
		for _, u := range g.lanURLs(found) {
			s := u.URL
			if u.Fingerprint != "" {
				s += " pinned"
			}
			out = append(out, s)
		}
		return strings.Join(out, ", ")
	}
	check := func(what, want string) {
		t.Helper()
		if got := urls(); got != want {
			t.Errorf("%s: %q, want %q", what, got, want)
		}
	}
	check("plain", "http://192.0.2.10:19999, http://[2001:db8::10]:19999")
	g.config.Tailnet = config.TailnetConfig{Enabled: true, Only: true}
	check("tailnet only", "")
	if raw, _ := json.Marshal(g.lanURLs(found)); string(raw) != "[]" {
		t.Errorf("no addresses are %s", raw)
	}
	g.config.Tailnet = config.TailnetConfig{}

	g.config.TLS = config.TLSListenerConfig{Enabled: true}
	check("TLS not up yet", "")
	source, err := tlscert.New(tlscert.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	g.lanTLS.Store(source)
	check("self-signed", "https://192.0.2.10:18790 pinned, https://[2001:db8::10]:18790 pinned")
	if got := g.lanURLs(found)[0].Fingerprint; got != source.Fingerprint {
		t.Errorf("fingerprint %q", got)
	}
	g.config.TLS.KeepPlain = true
	g.config.LAN.Addresses = []string{"gateway.example.com"}
	check("configured, both listeners", "https://gateway.example.com:18790 pinned, http://gateway.example.com:19999")
	g.config.LAN.Addresses = nil
	g.config.TLS.KeepPlain = false

	// ACME: trusted by name.
	g.config.TLS.ACME.Domains = []string{"gateway.example.com"}
	g.lanTLS.Store(&tlscert.Source{})
	check("acme", "https://gateway.example.com:18790")
	g.config.LAN.Addresses = []string{"192.0.2.10", "Gateway.example.com"}
	check("acme, configured", "https://Gateway.example.com:18790")
}

// An operator's certificate is pinned when it is self-signed, and otherwise
// offered only at the names it carries, without a fingerprint.
func TestLANURLsForAnOperatorsCertificate(t *testing.T) {
	dir := t.TempDir()
	caPub, caKey, _ := ed25519.GenerateKey(rand.Reader)
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Example CA"}, IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "gateway"}, NotBefore: ca.NotBefore, NotAfter: ca.NotAfter,
		DNSNames: []string{"gateway.example.com", "*.example.com", "localhost"}, IPAddresses: []net.IP{net.ParseIP("192.0.2.10")}}
	write := func(parent *x509.Certificate, signer ed25519.PrivateKey) *tlscert.Source {
		t.Helper()
		der, err := x509.CreateCertificate(rand.Reader, leaf, parent, pub, signer)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, _ := x509.MarshalPKCS8PrivateKey(key)
		c, k := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
		_ = os.WriteFile(c, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
		_ = os.WriteFile(k, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600)
		s, err := tlscert.New(tlscert.Options{Mode: tlscert.ModeFiles, CertFile: c, KeyFile: k})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, caPub, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	g := lanTestGateway("synthetic-test-secret")
	g.config.TLS = config.TLSListenerConfig{Enabled: true, Mode: tlscert.ModeFiles}
	found := func() []string { return []string{"192.0.2.10", "192.0.2.11"} }

	g.lanTLS.Store(write(caCert, caKey))
	want := []protocol.LANURL{{URL: "https://192.0.2.10:18790"}, {URL: "https://gateway.example.com:18790"}}
	if got := g.lanURLs(found); !slices.Equal(got, want) {
		t.Errorf("from an authority: %v", got)
	}
	g.lanTLS.Store(write(leaf, key))
	if got := g.lanURLs(found); len(got) != 2 || got[1].URL != "https://192.0.2.11:18790" || !strings.HasPrefix(got[1].Fingerprint, "SHA256:") {
		t.Errorf("self-signed file: %v", got)
	}
}

func TestStartTLSOffersItsCertificate(t *testing.T) {
	g := lanTestGateway("synthetic-test-secret")
	g.config.DataDir, g.logger = t.TempDir(), slog.New(slog.DiscardHandler)
	g.config.TLS = config.TLSListenerConfig{Enabled: true, Port: freePort(t)}
	stop, err := g.startTLS(http.HandlerFunc(g.handleIdentity))
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	urls := g.lanURLs(func() []string { return []string{"127.0.0.1"} })
	if len(urls) != 1 {
		t.Fatalf("%v", urls)
	}
	conn, err := tls.Dial("tcp", strings.TrimPrefix(urls[0].URL, "https://"), &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if got := tlscert.Fingerprint(conn.ConnectionState().PeerCertificates[0].Raw); got != urls[0].Fingerprint {
		t.Errorf("offered %s, served %s", urls[0].Fingerprint, got)
	}
}

func TestLANInterfacesAndAddresses(t *testing.T) {
	up := net.FlagUp | net.FlagBroadcast
	for name, want := range map[string]bool{"eth0": true, "en0": true, "enp3s0": true, "wlan0": true, "br0": true, "bond0": true,
		"docker0": false, "br-0a1b2c3d": false, "veth12": false, "virbr0": false, "podman1": false, "cni0": false, "flannel.1": false,
		"bridge100": false, "vmenet0": false, "tailscale0": false, "utun4": false, "wg0": false} {
		if lanInterface(name, up) != want {
			t.Errorf("%s: %t", name, !want)
		}
	}
	if lanInterface("eth0", net.FlagBroadcast) || lanInterface("lo", up|net.FlagLoopback) || lanInterface("x0", up|net.FlagPointToPoint) {
		t.Error("a down, loopback or point-to-point interface is offered")
	}
	// Built from ranges, so no address here looks like a real one.
	for s, want := range map[string]bool{"10.0.0.0/8": true, "172.16.0.0/12": true, "192.168.0.0/16": true, "fc00::/7": true,
		"127.0.0.0/8": false, "169.254.0.0/16": false, "100.64.0.0/10": false, "fe80::/10": false, "fd7a:115c:a1e0::/48": false,
		"192.0.2.0/24": false, "2001:db8::/32": false} {
		if ip := netip.MustParsePrefix(s).Addr().Next(); lanAddr(ip) != want {
			t.Errorf("%s: %t", ip, !want)
		}
	}
}

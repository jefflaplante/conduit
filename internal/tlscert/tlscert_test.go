package tlscert

import (
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestSelfSignedIsCreatedOnceAndKept(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tls")
	now := time.Now()

	first, created, err := LoadOrCreateSelfSigned(dir, []string{"conduit.example", "192.0.2.10"}, now)
	if err != nil || !created {
		t.Fatalf("first load: created=%v err=%v", created, err)
	}
	info := Describe(first.Leaf)
	for _, want := range []string{"localhost", "127.0.0.1", "::1", "conduit.example", "192.0.2.10"} {
		found := false
		for _, n := range info.Names {
			if n == want {
				found = true
			}
		}
		if !found {
			t.Errorf("certificate lacks %s (has %v)", want, info.Names)
		}
	}
	if !strings.HasPrefix(info.Fingerprint, "SHA256:") || len(info.Fingerprint) != len("SHA256:")+32*3-1 {
		t.Errorf("fingerprint = %q", info.Fingerprint)
	}
	if info.NotAfter.Before(now.Add(9 * 365 * 24 * time.Hour)) {
		t.Errorf("certificate expires too soon: %s", info.NotAfter)
	}

	if runtime.GOOS != "windows" {
		st, err := os.Stat(filepath.Join(dir, keyFileName))
		if err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("key file mode = %v, %v; want 0600", st.Mode().Perm(), err)
		}
	}

	// A restart, even with different hosts, keeps the certificate clients
	// have pinned.
	second, created, err := LoadOrCreateSelfSigned(dir, []string{"other.example"}, now)
	if err != nil || created {
		t.Fatalf("second load: created=%v err=%v", created, err)
	}
	if Fingerprint(second.Leaf.Raw) != info.Fingerprint {
		t.Error("the certificate changed across a restart")
	}

	// Past its expiry it is replaced.
	later, created, err := LoadOrCreateSelfSigned(dir, nil, now.Add(11*365*24*time.Hour))
	if err != nil || !created || Fingerprint(later.Leaf.Raw) == info.Fingerprint {
		t.Fatalf("expired certificate not replaced: created=%v err=%v", created, err)
	}

	// Regenerate replaces it on demand.
	regen, err := Regenerate(dir, nil, now)
	if err != nil || Fingerprint(regen.Leaf.Raw) == Fingerprint(later.Leaf.Raw) {
		t.Fatalf("Regenerate did not produce a new certificate: %v", err)
	}
}

// A client that pins the fingerprint, and trusts nothing else, can talk to
// a server using the self-signed certificate. This is what Aegis does.
func TestPinnedClientConnects(t *testing.T) {
	src, err := New(Options{Mode: ModeSelfSigned, Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if src.Fingerprint == "" || !strings.Contains(src.Summary, "self-signed") {
		t.Fatalf("source = %+v", src)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	srv.TLS = src.Config
	srv.StartTLS()
	defer srv.Close()

	pinned := func(pin string) *http.Client {
		return &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true, // trust is decided by the pin below
			VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
				if len(raw) == 0 || Fingerprint(raw[0]) != pin {
					return x509.CertificateInvalidError{Reason: x509.NotAuthorizedToSign}
				}
				return nil
			},
		}}}
	}
	resp, err := pinned(src.Fingerprint).Get(srv.URL)
	if err != nil {
		t.Fatalf("pinned client: %v", err)
	}
	resp.Body.Close()
	if _, err := pinned("SHA256:00").Get(srv.URL); err == nil {
		t.Error("a client with the wrong pin connected")
	}
	// And a client relying on the system's authorities must refuse it.
	if _, err := (&http.Client{Transport: &http.Transport{}}).Get(srv.URL); err == nil {
		t.Error("an unpinned client trusted the self-signed certificate")
	}
}

func TestFilesModeReloadsAReplacedCertificate(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	if _, err := Regenerate(a, []string{"a.example"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	second, err := Regenerate(b, []string{"b.example"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	certFile, keyFile := filepath.Join(a, certFileName), filepath.Join(a, keyFileName)

	clock := time.Now()
	r := &fileReloader{certFile: certFile, keyFile: keyFile, now: func() time.Time { return clock }}
	if err := r.load(); err != nil {
		t.Fatal(err)
	}
	first, _ := r.get(nil)
	before := Fingerprint(first.Leaf.Raw)

	// The renewer replaces both files.
	for _, name := range []string{keyFileName, certFileName} {
		data, err := os.ReadFile(filepath.Join(b, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(a, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(certFile, future, future); err != nil {
		t.Fatal(err)
	}

	// Not looked at again within the same half minute.
	if c, _ := r.get(nil); Fingerprint(c.Leaf.Raw) != before {
		t.Error("reloaded before the check interval")
	}
	clock = clock.Add(31 * time.Second)
	c, _ := r.get(nil)
	if Fingerprint(c.Leaf.Raw) != Fingerprint(second.Leaf.Raw) {
		t.Error("the replaced certificate was not picked up")
	}

	// A broken replacement keeps the last good certificate.
	if err := os.WriteFile(certFile, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	later := future.Add(time.Hour)
	_ = os.Chtimes(certFile, later, later)
	clock = clock.Add(31 * time.Second)
	if c, _ := r.get(nil); Fingerprint(c.Leaf.Raw) != Fingerprint(second.Leaf.Raw) {
		t.Error("a bad certificate file replaced the good one")
	}
}

func TestNewRejectsIncompleteOptions(t *testing.T) {
	for name, opts := range map[string]Options{
		"files without paths":  {Mode: ModeFiles},
		"acme without domains": {Mode: ModeACME, ACME: ACMEOptions{CacheDir: t.TempDir()}},
		"acme without a cache": {Mode: ModeACME, ACME: ACMEOptions{Domains: []string{"gw.example"}}},
		"unknown mode":         {Mode: "magic"},
		"self-signed, no dir":  {Mode: ModeSelfSigned},
	} {
		if _, err := New(opts); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	src, err := New(Options{Mode: ModeACME, ACME: ACMEOptions{Domains: []string{"gw.example"}, CacheDir: t.TempDir()}})
	if err != nil || src.Fingerprint != "" || src.Config.GetCertificate == nil {
		t.Fatalf("acme source = %+v, %v", src, err)
	}
}

func TestFingerprintFormat(t *testing.T) {
	got := Fingerprint([]byte("abc"))
	want := "SHA256:ba:78:16:bf:8f:01:cf:ea:41:41:40:de:5d:ae:22:23:b0:03:61:a3:96:17:7a:9c:b4:10:ff:61:f2:00:15:ad"
	if got != want {
		t.Errorf("Fingerprint = %s", got)
	}
	if ip := net.ParseIP("192.0.2.10"); ip == nil {
		t.Fatal("test address did not parse")
	}
}

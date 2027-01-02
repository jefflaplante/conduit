// Package tlscert provides the certificate behind the gateway's TLS
// listener, from one of three sources:
//
//   - self_signed: a certificate the gateway makes for itself on first
//     start and keeps. Clients trust it by its fingerprint (pinning), which
//     needs no certificate authority and no public name.
//   - files: a certificate and key supplied by the operator, re-read when
//     the file changes so an external renewer needs no restart.
//   - acme: certificates obtained and renewed automatically from an ACME
//     certificate authority (acme.go).
package tlscert

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Modes.
const (
	ModeSelfSigned = "self_signed"
	ModeFiles      = "files"
	ModeACME       = "acme"
)

const (
	certFileName = "cert.pem"
	keyFileName  = "key.pem"
	// selfSignedLife is long on purpose: clients pin this certificate, so
	// replacing it means re-trusting it on every device.
	selfSignedLife = 10 * 365 * 24 * time.Hour
)

// ACMEOptions configures automatic certificates.
type ACMEOptions struct {
	Domains      []string
	Email        string
	DirectoryURL string // empty = Let's Encrypt
	CacheDir     string
}

// Options selects and configures a certificate source.
type Options struct {
	Mode     string
	Dir      string   // where the self-signed pair lives
	Hosts    []string // extra names and addresses for the self-signed certificate
	CertFile string
	KeyFile  string
	ACME     ACMEOptions
}

// Source is a ready TLS configuration plus what an operator needs to know
// about it.
type Source struct {
	Config *tls.Config
	// Fingerprint of the certificate clients should pin. Empty for ACME,
	// whose certificates change and are trusted through their authority.
	Fingerprint string
	// Leaf returns the certificate being served now, which for files may
	// have been replaced since the start. Nil for ACME.
	Leaf func() *x509.Certificate
	// Summary is one line for the startup log.
	Summary string
}

// New builds the certificate source for opts.
func New(opts Options) (*Source, error) {
	base := &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}}
	switch opts.Mode {
	case "", ModeSelfSigned:
		cert, created, err := LoadOrCreateSelfSigned(opts.Dir, opts.Hosts, time.Now())
		if err != nil {
			return nil, err
		}
		base.Certificates = []tls.Certificate{cert}
		info := Describe(cert.Leaf)
		what := "self-signed certificate"
		if created {
			what = "new self-signed certificate created"
		}
		return &Source{
			Config:      base,
			Fingerprint: info.Fingerprint,
			Leaf:        func() *x509.Certificate { return cert.Leaf },
			Summary:     fmt.Sprintf("%s, valid until %s, names %s", what, info.NotAfter.Format("2006-01-02"), strings.Join(info.Names, ", ")),
		}, nil

	case ModeFiles:
		if opts.CertFile == "" || opts.KeyFile == "" {
			return nil, errors.New("tls: mode \"files\" needs cert_file and key_file")
		}
		r := &fileReloader{certFile: opts.CertFile, keyFile: opts.KeyFile, now: time.Now}
		if err := r.load(); err != nil {
			return nil, fmt.Errorf("tls: %w", err)
		}
		base.GetCertificate = r.get
		info := Describe(r.cert.Leaf)
		return &Source{
			Config:      base,
			Fingerprint: info.Fingerprint,
			Leaf: func() *x509.Certificate {
				c, _ := r.get(nil)
				return c.Leaf
			},
			Summary: fmt.Sprintf("certificate from %s, valid until %s, names %s", opts.CertFile, info.NotAfter.Format("2006-01-02"), strings.Join(info.Names, ", ")),
		}, nil

	case ModeACME:
		return newACME(base, opts.ACME)
	}
	return nil, fmt.Errorf("tls: unknown mode %q (use self_signed, files or acme)", opts.Mode)
}

// Info describes one certificate.
type Info struct {
	Fingerprint string
	Names       []string
	NotAfter    time.Time
}

// Describe summarizes a parsed certificate.
func Describe(cert *x509.Certificate) Info {
	if cert == nil {
		return Info{}
	}
	names := append([]string{}, cert.DNSNames...)
	for _, ip := range cert.IPAddresses {
		names = append(names, ip.String())
	}
	sort.Strings(names)
	return Info{Fingerprint: Fingerprint(cert.Raw), Names: names, NotAfter: cert.NotAfter}
}

// Fingerprint is the SHA-256 of a certificate's DER bytes, written the way
// clients display it: "SHA256:" followed by colon-separated hex pairs.
func Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	raw := hex.EncodeToString(sum[:])
	pairs := make([]string, 0, len(raw)/2)
	for i := 0; i < len(raw); i += 2 {
		pairs = append(pairs, raw[i:i+2])
	}
	return "SHA256:" + strings.Join(pairs, ":")
}

// IsSelfSigned reports whether cert was signed with its own key, so that no
// authority vouches for it and a client can only pin it.
func IsSelfSigned(cert *x509.Certificate) bool {
	return cert != nil && bytes.Equal(cert.RawIssuer, cert.RawSubject) &&
		cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature) == nil
}

// defaultHosts are always on the self-signed certificate: every way of
// naming this machine from itself, plus its host name.
func defaultHosts() []string {
	hosts := []string{"localhost", "127.0.0.1", "::1"}
	if name, err := os.Hostname(); err == nil && name != "" {
		hosts = append(hosts, name)
	}
	return hosts
}

// LoadOrCreateSelfSigned returns the gateway's own certificate from dir,
// creating it on first use. An existing certificate is kept as long as it
// parses and has not expired, even if hosts has changed since: clients pin
// it, so it is only replaced deliberately (Regenerate).
func LoadOrCreateSelfSigned(dir string, hosts []string, now time.Time) (tls.Certificate, bool, error) {
	if dir == "" {
		return tls.Certificate{}, false, errors.New("tls: no directory for the self-signed certificate")
	}
	certPath, keyPath := filepath.Join(dir, certFileName), filepath.Join(dir, keyFileName)
	if cert, err := loadPair(certPath, keyPath); err == nil && now.Before(cert.Leaf.NotAfter) {
		return cert, false, nil
	}
	cert, err := Regenerate(dir, hosts, now)
	return cert, err == nil, err
}

// Regenerate writes a fresh self-signed certificate and key into dir,
// replacing any that are there. Every client that pinned the old one must
// trust the new fingerprint.
func Regenerate(dir string, hosts []string, now time.Time) (tls.Certificate, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return tls.Certificate{}, fmt.Errorf("tls: %w", err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("tls: generate key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("tls: serial: %w", err)
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "Conduit gateway"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(selfSignedLife),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	seen := map[string]bool{}
	for _, h := range append(defaultHosts(), hosts...) {
		h = strings.TrimSpace(h)
		if h == "" || seen[strings.ToLower(h)] {
			continue
		}
		seen[strings.ToLower(h)] = true
		if ip := net.ParseIP(h); ip != nil {
			template.IPAddresses = append(template.IPAddresses, ip)
		} else {
			template.DNSNames = append(template.DNSNames, h)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("tls: create certificate: %w", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("tls: encode key: %w", err)
	}
	certPath, keyPath := filepath.Join(dir, certFileName), filepath.Join(dir, keyFileName)
	// Key first and private: a crash between the two writes must not leave
	// a readable key beside a certificate that does not match it.
	if err := writeFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		return tls.Certificate{}, err
	}
	if err := writeFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return tls.Certificate{}, err
	}
	return loadPair(certPath, keyPath)
}

func writeFile(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return fmt.Errorf("tls: %w", err)
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return fmt.Errorf("tls: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("tls: %w", err)
	}
	return nil
}

func loadPair(certPath, keyPath string) (tls.Certificate, error) {
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return tls.Certificate{}, err
	}
	if cert.Leaf == nil {
		leaf, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			return tls.Certificate{}, err
		}
		cert.Leaf = leaf
	}
	return cert, nil
}

// fileReloader serves an operator-supplied certificate and picks up a
// replacement without a restart. It looks at the file at most twice a
// minute, and keeps serving the old certificate if the new one is bad.
type fileReloader struct {
	certFile, keyFile string
	now               func() time.Time

	mu        sync.Mutex
	cert      *tls.Certificate
	modTime   time.Time
	lastCheck time.Time
}

func (r *fileReloader) load() error {
	info, err := os.Stat(r.certFile)
	if err != nil {
		return err
	}
	cert, err := loadPair(r.certFile, r.keyFile)
	if err != nil {
		return err
	}
	r.cert, r.modTime, r.lastCheck = &cert, info.ModTime(), r.now()
	return nil
}

func (r *fileReloader) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if now := r.now(); now.Sub(r.lastCheck) >= 30*time.Second {
		r.lastCheck = now
		if info, err := os.Stat(r.certFile); err == nil && !info.ModTime().Equal(r.modTime) {
			if cert, err := loadPair(r.certFile, r.keyFile); err == nil {
				r.cert, r.modTime = &cert, info.ModTime()
			}
		}
	}
	return r.cert, nil
}

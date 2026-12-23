// Package apns sends alert notifications to Apple Push Notification
// service with a token-based (.p8, ES256) provider key. It is the only
// code in Conduit that talks to Apple, and it uses the standard library
// only: crypto/ecdsa for the provider token, net/http (HTTP/2 over TLS)
// for the requests. See docs/push.md.
package apns

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"regexp"
)

// Environment is the APNs environment a key and a device token belong to.
// Development-signed apps get sandbox tokens; App Store, TestFlight and
// Developer ID apps get production tokens.
type Environment string

const (
	Sandbox    Environment = "sandbox"
	Production Environment = "production"
)

// Valid reports whether e is one of the two environments.
func (e Environment) Valid() bool { return e == Sandbox || e == Production }

// Host is the environment's APNs host. Not configurable: tests reach a
// fake server through WithBaseURL.
func (e Environment) Host() string {
	if e == Production {
		return "https://api.push.apple.com"
	}
	return "https://api.sandbox.push.apple.com"
}

// idPattern is a Team ID or a Key ID: ten upper-case letters and digits.
var idPattern = regexp.MustCompile(`^[A-Z0-9]{10}$`)

// ValidID reports whether s looks like a Team ID or Key ID.
func ValidID(s string) bool { return idPattern.MatchString(s) }

// Key is a provider key: the private key Apple issued as a .p8 file, its
// Key ID and the team it belongs to. It prints as "[redacted]" under
// every fmt verb so it cannot reach a log by accident.
type Key struct {
	ID     string
	TeamID string
	priv   *ecdsa.PrivateKey
}

func (k *Key) String() string   { return "[redacted]" }
func (k *Key) GoString() string { return "[redacted]" }

// LoadKey reads a .p8 file. The file must be a regular file that neither
// the group nor others can read, and hold a PKCS#8 P-256 private key.
func LoadKey(path, keyID, teamID string) (*Key, error) {
	if !ValidID(keyID) {
		return nil, fmt.Errorf("apns: key id must be 10 letters and digits")
	}
	if !ValidID(teamID) {
		return nil, fmt.Errorf("apns: team id must be 10 letters and digits")
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("apns: key file: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("apns: key file %s is not a regular file", path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("apns: key file %s can be read by others (mode %#o); chmod 600 it", path, fi.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("apns: key file: %w", err)
	}
	priv, err := ParseKey(data)
	if err != nil {
		return nil, fmt.Errorf("apns: key file %s: %w", path, err)
	}
	return &Key{ID: keyID, TeamID: teamID, priv: priv}, nil
}

// ParseKey decodes a PEM "PRIVATE KEY" block holding a PKCS#8 P-256 key,
// the form Apple's .p8 files take.
func ParseKey(data []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("no PEM block")
	}
	if block.Type != "PRIVATE KEY" {
		return nil, fmt.Errorf("PEM block is %q, want PRIVATE KEY (PKCS#8)", block.Type)
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	ec, ok := k.(*ecdsa.PrivateKey)
	if !ok || ec.Curve != elliptic.P256() {
		return nil, errors.New("not an EC P-256 key")
	}
	return ec, nil
}

// NewKey wraps a private key (tests).
func NewKey(priv *ecdsa.PrivateKey, keyID, teamID string) *Key {
	return &Key{ID: keyID, TeamID: teamID, priv: priv}
}

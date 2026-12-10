package maintenance

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"

	"conduit/internal/auth"
	"conduit/internal/config"
)

// AuditRefPurpose names the key derived from the gateway's token secret
// (auth.TokenStorage.DeriveKey) that keys the deletion audit's references
// to values that must not appear there themselves (pairing codes, session
// keys that embed chat ids): an HMAC, so the log cannot be matched against
// guessed values without the key. The key changes only with the token
// secret, which also invalidates every token.
const AuditRefPurpose = "housekeeping.audit-ref.v1"

// AuditRef is prefix + "_" + the first 12 bytes (hex) of HMAC-SHA256(key,
// value). Without a key (no token secret could be resolved) it falls back
// to plain SHA-256, which still hides the value but can be matched against
// a guess.
func AuditRef(key []byte, prefix, value string) string {
	var sum []byte
	if len(key) > 0 {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(value))
		sum = mac.Sum(nil)
	} else {
		s := sha256.Sum256([]byte(value))
		sum = s[:]
	}
	return prefix + "_" + hex.EncodeToString(sum[:12])
}

// AuditKeyFor derives the audit key from cfg's token secret, nil when it
// cannot be resolved. Call it only when a reference is about to be
// written: resolving the secret may create it on a fresh install.
func AuditKeyFor(cfg *config.Config) []byte {
	if cfg == nil {
		return nil
	}
	s, err := auth.ResolveTokenStore(cfg)
	if err != nil || s.Secret == "" {
		return nil
	}
	return auth.NewTokenStorage(nil, s.Secret).DeriveKey(AuditRefPurpose)
}

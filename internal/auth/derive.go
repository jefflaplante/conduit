package auth

import (
	"crypto/hmac"
	"crypto/sha256"
)

// derivePrefix separates derived keys from token hashes: a raw token never
// contains a NUL byte, so no token hashes to a derived key.
const derivePrefix = "conduit derived key\x00"

// DeriveKey returns a 32-byte key for another use of the server's HMAC
// secret (HMAC-SHA256 of the secret over purpose). Each purpose gets its
// own key, none reveals the secret or a token hash, and each changes only
// when the secret is rotated. It returns nil when the storage has no
// secret.
func (ts *TokenStorage) DeriveKey(purpose string) []byte {
	if ts == nil || len(ts.secret) == 0 {
		return nil
	}
	mac := hmac.New(sha256.New, ts.secret)
	mac.Write([]byte(derivePrefix + purpose))
	return mac.Sum(nil)
}

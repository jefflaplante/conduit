package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// Sender handles: how a person sees another member when the household
// hides member names (members.HouseholdSettings.MemberNamesVisible off).
// A member id usually spells a name, so it is never shown then; the
// relay_notice frame, relay_mutes, the relay inbox and item authors carry
// an opaque handle instead, which relay_mute and the Relay tool's mute and
// unmute accept. Mutes stay stored by principal id: a handle is resolved
// to the member on the way in.
//
// A handle is "s_" and the first 16 hex digits of HMAC-SHA256(key,
// recipient NUL sender). It is stable for one (recipient, sender) pair,
// differs between recipients (two members cannot compare notes to learn
// they heard from the same person), and without the key reveals nothing
// about the sender. The key is derived from the gateway's token HMAC
// secret (auth.TokenStorage.DeriveKey, purpose handleKeyPurpose), so
// handles survive restarts and change only when that secret is rotated,
// which also invalidates every token. No new secret is stored.

// handleKeyPurpose names the derived key.
const handleKeyPurpose = "household.relay-sender-handle.v1"

// handleHexLen is how many hex digits of the HMAC a handle keeps (64 bits).
const handleHexLen = 16

// senderHandle is recipient's handle for sender.
func senderHandle(key []byte, recipient, sender string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(recipient))
	mac.Write([]byte{0})
	mac.Write([]byte(sender))
	return "s_" + hex.EncodeToString(mac.Sum(nil))[:handleHexLen]
}

// isSenderHandle reports whether raw has the form of a handle.
func isSenderHandle(raw string) bool {
	h, ok := strings.CutPrefix(raw, "s_")
	if !ok || len(h) != handleHexLen {
		return false
	}
	for _, r := range h {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// randomHandleKey is the key of a household the gateway has not given a
// derived one (tests): handles are then stable for the process only.
func randomHandleKey() []byte {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		panic("household: no randomness for the sender-handle key: " + err.Error())
	}
	return k
}

// senderFor resolves the sender a mute or unmute names: first anyone the
// caller has muted, by the id or handle relay_mutes shows (a former
// member included, so they can still be unmuted); then a handle of a
// registered member; then an id or name the caller may see (resolve).
func (r *relayView) senderFor(ctx context.Context, c householdCaller, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errNoPerson
	}
	s, err := r.h.openStore(false)
	if err != nil {
		return "", r.h.safeErr(r.p, "relay.mutes", err)
	}
	if s != nil {
		ids, err := s.Mutes(ctx, r.p)
		if err != nil {
			return "", r.h.safeErr(r.p, "relay.mutes", err)
		}
		for _, id := range ids {
			if c.idFor(id) == raw {
				return id, nil
			}
		}
	}
	if isSenderHandle(raw) {
		for _, m := range c.hh.Members {
			if m.ID != c.p.ID && senderHandle(c.key, c.p.ID, m.ID) == raw {
				return m.ID, nil
			}
		}
		return "", errNoPerson
	}
	person, err := c.resolve(raw, r.h.now())
	if err != nil {
		return "", err
	}
	if person.You {
		return "", errNoPerson
	}
	return person.ID, nil
}

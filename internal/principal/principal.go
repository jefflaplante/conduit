// Package principal names who a turn acts for: the owner, a member of the
// household, or the gateway itself (system). It is the identity the owner
// gates check, in place of "a live human started this turn", which used to
// stand in for "the owner" (multi-user design, phase 0).
//
// A principal is resolved only at ingress (token role, Telegram pairing,
// TUI, scheduler, sub-agent parent, the session's recorded principal), never
// from model output or from fields a client sends. It travels on the turn's
// context (With, From) and is recorded on the session under
// SessionContextKey, so a path that lost the context (a wake) still finds it.
// A context without one is the system principal, never the owner: every
// check fails closed.
//
// The package is a stdlib-only leaf so the gateway, tools, the approval
// primitive and the policy engine can all import it.
package principal

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

// Kind is the class of a principal.
type Kind string

// Kinds.
const (
	KindOwner  Kind = "owner"
	KindMember Kind = "member"
	KindSystem Kind = "system"
)

// Fixed IDs and the member ID prefix.
const (
	OwnerID      = "owner"
	SystemID     = "system"
	MemberPrefix = "m_"
)

// SessionContextKey is the session-context key holding the session's
// principal ID. Only the gateway writes it (sessions.Store refuses it on the
// generic context setters).
const SessionContextKey = "principal"

// maxMemberSlug bounds the part of a member ID after MemberPrefix.
const maxMemberSlug = 32

// memberSlugRe is the part of a member ID after MemberPrefix: lower-case
// letters, digits, '_' and '-', starting with a letter or digit.
var memberSlugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// Principal is who a turn acts for. The zero value is not valid; use Owner,
// System, Member or Parse.
type Principal struct {
	// ID is OwnerID, SystemID or a member ID ("m_ana").
	ID   string
	Kind Kind
}

// The two fixed principals.
var (
	Owner  = Principal{ID: OwnerID, Kind: KindOwner}
	System = Principal{ID: SystemID, Kind: KindSystem}
)

// Member returns the member principal with id, which must be MemberPrefix
// followed by a slug (see memberSlugRe, at most 32 characters).
func Member(id string) (Principal, error) {
	if !validMemberID(id) {
		return Principal{}, fmt.Errorf("invalid member principal %q (want %s followed by 1-%d of a-z, 0-9, '_' or '-')", id, MemberPrefix, maxMemberSlug)
	}
	return Principal{ID: id, Kind: KindMember}, nil
}

// Parse returns the principal named by id: OwnerID, SystemID or a member
// ID. Surrounding spaces are ignored; nothing else is normalized, so a
// stored value that is not exactly valid is refused rather than guessed.
func Parse(id string) (Principal, error) {
	switch id = strings.TrimSpace(id); id {
	case OwnerID:
		return Owner, nil
	case SystemID:
		return System, nil
	}
	return Member(id)
}

func validMemberID(id string) bool {
	slug, ok := strings.CutPrefix(id, MemberPrefix)
	return ok && len(slug) <= maxMemberSlug && memberSlugRe.MatchString(slug)
}

// Valid reports whether p is Owner, System or a well-formed member. A
// mismatched pair (an owner Kind with a member ID) is not valid.
func (p Principal) Valid() bool {
	switch p.Kind {
	case KindOwner:
		return p.ID == OwnerID
	case KindSystem:
		return p.ID == SystemID
	case KindMember:
		return validMemberID(p.ID)
	}
	return false
}

// IsOwner reports whether p is the owner. It is the only owner test: no
// other field (interactivity, channel, token name) makes a principal the
// owner.
func (p Principal) IsOwner() bool { return p == Owner }

// IsMember reports whether p is a well-formed member.
func (p Principal) IsMember() bool { return p.Kind == KindMember && validMemberID(p.ID) }

// IsZero reports whether p is the zero value (not resolved).
func (p Principal) IsZero() bool { return p == Principal{} }

// String returns the ID, as written in audit lines.
func (p Principal) String() string { return p.ID }

type ctxKey struct{}

// With returns ctx carrying p. An invalid p (including the zero value) is
// recorded as System, so a caller that failed to resolve a principal cannot
// produce an owner context by accident.
func With(ctx context.Context, p Principal) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if !p.Valid() {
		p = System
	}
	return context.WithValue(ctx, ctxKey{}, p)
}

// From returns the principal on ctx. ok is false when ctx carries none (or
// is nil); the principal is then System, never the owner.
func From(ctx context.Context) (Principal, bool) {
	if ctx == nil {
		return System, false
	}
	p, ok := ctx.Value(ctxKey{}).(Principal)
	if !ok || !p.Valid() {
		return System, false
	}
	return p, true
}

// IsOwner reports whether ctx carries the owner principal.
func IsOwner(ctx context.Context) bool {
	p, _ := From(ctx)
	return p.IsOwner()
}

type displayNameKey struct{}

// WithDisplayName attaches the display name of the turn's principal (a
// member's name from the members registry), for the member prompt.
func WithDisplayName(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, displayNameKey{}, name)
}

// DisplayName returns the name WithDisplayName attached, or "".
func DisplayName(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	s, _ := ctx.Value(displayNameKey{}).(string)
	return s
}

package auth

import (
	"fmt"
	"strings"

	"conduit/internal/principal"
)

// Token roles (conduit-31jg.67, conduit-31jg.55). A token's role lives in
// its metadata under MetadataKeyRole; no schema change is needed.
//
//   - owner: the human operator. May open any session, act as any user ID
//     and approve owner actions.
//   - automation: scripts and services. Confined to sessions whose user is
//     the token's client name, cannot claim another user ID, cannot approve
//     anything, and its turns are non-interactive (owner-account actions
//     fail closed instead of prompting).
//   - member: a household member (multi-user design, phase 1). The token
//     also names the member's principal under MetadataKeyPrincipal; it is
//     minted only by `conduit member invite`, and its client name equals
//     the principal ID.
const (
	MetadataKeyRole      = "role"
	MetadataKeyPrincipal = "principal"
	RoleOwner            = "owner"
	RoleAutomation       = "automation"
	RoleMember           = "member"
)

// DefaultRole is the role of a token created before roles existed.
// Owner decision 2026-10-01: untagged tokens keep their previous (owner)
// powers so a deploy breaks nothing; the gateway logs a warning until the
// token is tagged with `conduit token set-role`.
const DefaultRole = RoleOwner

// ParseRole validates a role name (case-insensitive).
func ParseRole(s string) (string, error) {
	switch r := strings.ToLower(strings.TrimSpace(s)); r {
	case RoleOwner, RoleAutomation, RoleMember:
		return r, nil
	default:
		return "", fmt.Errorf("invalid role %q (want %q, %q or %q)", s, RoleOwner, RoleAutomation, RoleMember)
	}
}

// TokenRole returns the role recorded in a token's metadata. explicit is
// false when the token has no valid role and DefaultRole applies.
func TokenRole(metadata map[string]string) (role string, explicit bool) {
	if r, err := ParseRole(metadata[MetadataKeyRole]); err == nil {
		return r, true
	}
	return DefaultRole, false
}

// RolePrincipal is the principal a token with role acts for, from the role
// alone: the owner for owner tokens (untagged tokens included, via
// DefaultRole), the system for everything else. A member token needs its
// principal too; use TokenPrincipal.
func RolePrincipal(role string) principal.Principal {
	if role == RoleOwner {
		return principal.Owner
	}
	return principal.System
}

// TokenPrincipal is the principal a token acts for, from its metadata: the
// owner for owner and untagged tokens, the member named under
// MetadataKeyPrincipal for member tokens, and the system for automation
// tokens and for a member token whose principal is missing or not a member
// (fail closed: such a token can never act as the owner or a member).
func TokenPrincipal(metadata map[string]string) principal.Principal {
	role, _ := TokenRole(metadata)
	if role != RoleMember {
		return RolePrincipal(role)
	}
	p, err := principal.Member(metadata[MetadataKeyPrincipal])
	if err != nil {
		return principal.System
	}
	return p
}

// MemberTokenMetadata is the metadata of a member token for memberID.
func MemberTokenMetadata(memberID string) (map[string]string, error) {
	if _, err := principal.Member(memberID); err != nil {
		return nil, err
	}
	return map[string]string{MetadataKeyRole: RoleMember, MetadataKeyPrincipal: memberID}, nil
}

// SetTokenRole records role in the token's metadata, keeping other keys.
// It never makes or unmakes a member token: a member token is bound to its
// principal when `conduit member invite` mints it, so turning another token
// into one (or a member's token into an owner token) is refused; revoke it
// and mint a new one instead.
func (ts *TokenStorage) SetTokenRole(tokenID, role string) error {
	r, err := ParseRole(role)
	if err != nil {
		return err
	}
	if r == RoleMember {
		return fmt.Errorf("member tokens are created with `conduit member invite`, not set-role")
	}
	info, err := ts.GetTokenInfo(tokenID)
	if err != nil {
		return err
	}
	if cur, _ := TokenRole(info.Metadata); cur == RoleMember || info.Metadata[MetadataKeyPrincipal] != "" {
		return fmt.Errorf("token %s is a member token; revoke it instead of changing its role", tokenID)
	}
	md := make(map[string]string, len(info.Metadata)+1)
	for k, v := range info.Metadata {
		md[k] = v
	}
	md[MetadataKeyRole] = r
	return ts.UpdateTokenMetadata(tokenID, md)
}

// ReservedClientPrefix starts the WebSocket identity of a household member
// ("principal:m_ana"). No token's client name may start with it, so no
// token can name itself after a member.
const ReservedClientPrefix = "principal:"

// checkClientName refuses client names a token may not have.
func checkClientName(name string) error {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(name)), ReservedClientPrefix) {
		return fmt.Errorf("client name %q is reserved: names starting %q identify household members", name, ReservedClientPrefix)
	}
	return nil
}

package auth

import (
	"testing"

	"conduit/internal/principal"
)

func TestParseRole(t *testing.T) {
	for in, want := range map[string]string{"owner": RoleOwner, " Automation ": RoleAutomation} {
		if got, err := ParseRole(in); err != nil || got != want {
			t.Errorf("ParseRole(%q) = %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "admin", "own"} {
		if _, err := ParseRole(bad); err == nil {
			t.Errorf("ParseRole(%q) should fail", bad)
		}
	}
}

// Tokens created before roles existed are owner (decision 2026-10-01) and
// reported as not explicit so the gateway can warn.
func TestTokenRole_DefaultForUntagged(t *testing.T) {
	for _, md := range []map[string]string{nil, {}, {"role": "bogus"}} {
		if role, explicit := TokenRole(md); role != RoleOwner || explicit {
			t.Errorf("TokenRole(%v) = %q, %v; want owner, not explicit", md, role, explicit)
		}
	}
	if role, explicit := TokenRole(map[string]string{"role": "automation"}); role != RoleAutomation || !explicit {
		t.Errorf("got %q, %v", role, explicit)
	}
}

func TestSetTokenRole_KeepsOtherMetadata(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()
	ts := NewTokenStorage(db, "test-secret")

	resp, err := ts.CreateToken(CreateTokenRequest{ClientName: "bot", Metadata: map[string]string{"team": "ops"}})
	if err != nil {
		t.Fatal(err)
	}
	id := resp.TokenInfo.TokenID
	if err := ts.SetTokenRole(id, "Automation"); err != nil {
		t.Fatal(err)
	}
	info, err := ts.GetTokenInfo(id)
	if err != nil {
		t.Fatal(err)
	}
	if info.Metadata["role"] != RoleAutomation || info.Metadata["team"] != "ops" {
		t.Fatalf("metadata = %v", info.Metadata)
	}
	// The role reaches the authenticated token info the gateway reads.
	got, err := ts.ValidateToken(resp.Token)
	if err != nil {
		t.Fatal(err)
	}
	if role, explicit := TokenRole(got.Metadata); role != RoleAutomation || !explicit {
		t.Fatalf("validated token role = %q, %v", role, explicit)
	}

	if err := ts.SetTokenRole(id, "admin"); err == nil {
		t.Fatal("invalid role accepted")
	}
	if err := ts.SetTokenRole("no-such-token", RoleOwner); err == nil {
		t.Fatal("unknown token accepted")
	}
}

// conduit-3ryz: tokens are found by a prefix of their token ID (what `token
// list` shows), not by a made-up token prefix.
func TestFindTokenByPrefix_TokenID(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()
	ts := NewTokenStorage(db, "test-secret")
	a, err := ts.CreateToken(CreateTokenRequest{ClientName: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ts.CreateToken(CreateTokenRequest{ClientName: "b"}); err != nil {
		t.Fatal(err)
	}

	id := a.TokenInfo.TokenID
	got, err := findTokenByPrefix(ts, displayID(id))
	if err != nil || got != id {
		t.Fatalf("findTokenByPrefix(%q) = %q, %v; want %q", displayID(id), got, err, id)
	}
	if _, err := findTokenByPrefix(ts, "claw_v1_"+id[:4]); err == nil {
		t.Fatal("the old fake display prefix must not match")
	}
	if _, err := findTokenByPrefix(ts, ""); err == nil {
		t.Fatal("empty prefix must not match every token")
	}
}

func TestRolePrincipal(t *testing.T) {
	if !RolePrincipal(RoleOwner).IsOwner() {
		t.Error("owner role is not the owner principal")
	}
	untagged, _ := TokenRole(map[string]string{})
	if !RolePrincipal(untagged).IsOwner() {
		t.Error("an untagged token is no longer the owner")
	}
	for _, r := range []string{RoleAutomation, "", "Owner", "member", "admin"} {
		if p := RolePrincipal(r); p.IsOwner() || p != principal.System {
			t.Errorf("role %q -> %+v, want system", r, p)
		}
	}
}

// A member token acts for its principal only when both the role and a
// well-formed member principal are present; anything else is the system,
// never the owner (multi-user phase 1).
func TestTokenPrincipal(t *testing.T) {
	ana, _ := principal.Member("m_ana")
	cases := []struct {
		md   map[string]string
		want principal.Principal
	}{
		{nil, principal.Owner},
		{map[string]string{"role": "owner"}, principal.Owner},
		{map[string]string{"role": "owner", "principal": "m_ana"}, principal.Owner},
		{map[string]string{"role": "automation", "principal": "m_ana"}, principal.System},
		{map[string]string{"role": "member", "principal": "m_ana"}, ana},
		{map[string]string{"role": "member"}, principal.System},
		{map[string]string{"role": "member", "principal": "owner"}, principal.System},
		{map[string]string{"role": "member", "principal": "system"}, principal.System},
		{map[string]string{"role": "member", "principal": "m_BAD"}, principal.System},
	}
	for i, c := range cases {
		if got := TokenPrincipal(c.md); got != c.want {
			t.Errorf("case %d: TokenPrincipal(%v) = %v, want %v", i, c.md, got, c.want)
		}
	}
	if _, err := MemberTokenMetadata("owner"); err == nil {
		t.Error("MemberTokenMetadata accepted the owner")
	}
}

func TestSetTokenRole_NeverMakesOrUnmakesMembers(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()
	ts := NewTokenStorage(db, "test-secret")

	plain, err := ts.CreateToken(CreateTokenRequest{ClientName: "bot", Metadata: map[string]string{"role": "automation"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := ts.SetTokenRole(plain.TokenInfo.TokenID, RoleMember); err == nil {
		t.Fatal("set-role made a member token")
	}
	md, _ := MemberTokenMetadata("m_ana")
	member, err := ts.CreateToken(CreateTokenRequest{ClientName: "m_ana", Metadata: md})
	if err != nil {
		t.Fatal(err)
	}
	if err := ts.SetTokenRole(member.TokenInfo.TokenID, RoleOwner); err == nil {
		t.Fatal("set-role promoted a member token to owner")
	}
	info, _ := ts.GetTokenInfo(member.TokenInfo.TokenID)
	if TokenPrincipal(info.Metadata).ID != "m_ana" {
		t.Fatalf("member token metadata changed: %v", info.Metadata)
	}
}

// Low(3): no token may name itself after a member's WS identity.
func TestCreateToken_RefusesReservedClientNames(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()
	ts := NewTokenStorage(db, "test-secret")
	for _, name := range []string{"principal:m_ana", "PRINCIPAL:x", " principal:"} {
		if _, err := ts.CreateToken(CreateTokenRequest{ClientName: name, Metadata: map[string]string{"role": "automation"}}); err == nil {
			t.Errorf("client name %q accepted", name)
		}
	}
	if _, err := ts.CreateToken(CreateTokenRequest{ClientName: "m_ana-laptop", Metadata: map[string]string{"role": "owner"}}); err != nil {
		t.Fatal(err)
	}
}

package auth

import (
	"context"
	"fmt"
	"time"

	"conduit/internal/database"
)

// Member token operations for `conduit member` (multi-user design, phase
// 1). They open the token store exactly as the server does (the same
// database and HMAC secret), so a token minted here validates on the
// server, and a revocation here is seen by the server's live-connection
// re-check (ws_token_recheck.go), which closes the member's connections.

// MemberToken is a freshly minted member token. Token is the secret and
// is shown once.
type MemberToken struct {
	Token     string
	TokenID   string
	ExpiresAt *time.Time
}

// CreateMemberToken mints a member token for memberID. Its client name is
// the principal ID, so its WebSocket identity cannot be another token's
// free-form name. The caller checks the members registry first.
func CreateMemberToken(c *CLIConfig, memberID, expiresIn string) (*MemberToken, error) {
	md, err := MemberTokenMetadata(memberID)
	if err != nil {
		return nil, err
	}
	var expiresAt *time.Time
	if expiresIn != "" {
		d, err := parseDuration(expiresIn)
		if err != nil {
			return nil, fmt.Errorf("invalid expires-in format: %w", err)
		}
		t := time.Now().Add(d)
		expiresAt = &t
	}
	storage, db, err := openTokenStorage(c)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	resp, err := storage.CreateToken(CreateTokenRequest{ClientName: memberID, ExpiresAt: expiresAt, Metadata: md})
	if err != nil {
		return nil, fmt.Errorf("failed to create token: %w", err)
	}
	return &MemberToken{Token: resp.Token, TokenID: resp.TokenInfo.TokenID, ExpiresAt: resp.TokenInfo.ExpiresAt}, nil
}

// RevokePrincipalTokens revokes every active token whose principal is
// memberID and returns how many it revoked.
func RevokePrincipalTokens(c *CLIConfig, memberID string) (int, error) {
	storage, db, err := openTokenStorage(c)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	list, err := storage.ListTokens("", false)
	if err != nil {
		return 0, fmt.Errorf("failed to list tokens: %w", err)
	}
	n := 0
	for _, t := range list {
		if TokenPrincipal(t.Metadata).ID != memberID && t.Metadata[MetadataKeyPrincipal] != memberID {
			continue
		}
		if err := storage.RevokeToken(t.TokenID); err != nil {
			return n, fmt.Errorf("failed to revoke token %s: %w", displayID(t.TokenID), err)
		}
		n++
	}
	// The phones that were notified through them.
	if err := database.ForgetPrincipalDevices(context.Background(), db, memberID); err != nil {
		return n, fmt.Errorf("failed to forget the member's phones: %w", err)
	}
	return n, nil
}

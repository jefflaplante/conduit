package telegram

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"

	"conduit/internal/principal"
)

// A pairing names the principal its chat acts for in the row's metadata
// JSON under MetadataKeyPrincipal (multi-user design, phase 0). Approval
// alone no longer makes a chat the owner: the principal does. A pairing
// without one is the owner, which is every pairing approved so far, so the
// existing owner keeps working with no data change. `pairing telegram
// approve <code> --principal m_<name>` pairs a household member instead
// (phase 1); `pairing telegram list` shows which chats hold owner power.
const MetadataKeyPrincipal = "principal"

// PairingPrincipal returns the principal userID's chat acts for: the one
// recorded on its newest approved pairing, or the owner when that pairing
// records none. A user with no approved pairing, unreadable metadata or a
// stored value that is not a valid owner or member principal is an error,
// never the owner.
func (p *PairingManager) PairingPrincipal(userID string) (principal.Principal, error) {
	// Approved rows that name different principals (a chat converted
	// without superseding, or a hand edit) cannot be resolved: refuse
	// rather than pick one (multi-user phase 1).
	var distinct int
	if err := p.db.QueryRow(`SELECT COUNT(DISTINCT `+rowPrincipalSQL+`) FROM telegram_pairings
		WHERE user_id = ? AND status = 'approved'`, userID).Scan(&distinct); err != nil {
		return principal.Principal{}, fmt.Errorf("read pairing principal: %w", err)
	}
	if distinct > 1 {
		return principal.Principal{}, fmt.Errorf("user %s has approved pairings for different principals; revoke and pair again", userID)
	}
	var md sql.NullString
	err := p.db.QueryRow(`
		SELECT metadata
		FROM telegram_pairings
		WHERE user_id = ? AND status = 'approved'
		ORDER BY created_at DESC, rowid DESC
		LIMIT 1
	`, userID).Scan(&md)
	if errors.Is(err, sql.ErrNoRows) {
		return principal.Principal{}, fmt.Errorf("user %s has no approved pairing", userID)
	}
	if err != nil {
		return principal.Principal{}, fmt.Errorf("read pairing principal: %w", err)
	}
	return pairingPrincipalFromMetadata(md.String)
}

// pairingPrincipalFromMetadata reads the principal from a pairing row's
// metadata JSON. No metadata, or no principal key, is the owner.
func pairingPrincipalFromMetadata(raw string) (principal.Principal, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return principal.Owner, nil
	}
	var md map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &md); err != nil {
		return principal.Principal{}, fmt.Errorf("pairing metadata is not a JSON object: %w", err)
	}
	v, ok := md[MetadataKeyPrincipal]
	if !ok {
		return principal.Owner, nil
	}
	var id string
	if err := json.Unmarshal(v, &id); err != nil {
		return principal.Principal{}, fmt.Errorf("pairing principal is not a string: %w", err)
	}
	pr, err := principal.Parse(id)
	if err != nil {
		return principal.Principal{}, fmt.Errorf("pairing principal: %w", err)
	}
	if !pr.IsOwner() && !pr.IsMember() {
		return principal.Principal{}, fmt.Errorf("pairing principal %q: a chat is the owner or a member", id)
	}
	return pr, nil
}

// PrincipalLabel is the PRINCIPAL column of `pairing telegram list`: the
// principal an approved pairing acts for ("owner" when it records none),
// "invalid" when its metadata cannot be read (such a chat's messages are
// dropped), and "-" for a pairing that is not approved.
func (p PairingInfo) PrincipalLabel() string {
	if p.Status != PairingStatusApproved {
		return "-"
	}
	id, ok := p.Metadata[MetadataKeyPrincipal]
	if !ok {
		if p.metadataInvalid {
			return "invalid"
		}
		return principal.OwnerID
	}
	pr, err := principal.Parse(id)
	if err != nil || (!pr.IsOwner() && !pr.IsMember()) {
		return "invalid"
	}
	return pr.ID
}

// pairedPrincipal returns the principal ID for a message from userID, who
// passed the pairing check: "" when pairing is off (the gateway treats an
// adapter without a principal model as the owner, as before), else the
// pairing's principal. ok is false when it cannot be resolved; the message
// is then dropped rather than delivered as the owner's.
func (a *Adapter) pairedPrincipal(userID string) (id string, ok bool) {
	if a.pairingMgr == nil {
		return "", true
	}
	pr, err := a.pairingMgr.PairingPrincipal(userID)
	if err != nil {
		log.Printf("[Telegram] Dropping message from user %s: %v", userID, err)
		return "", false
	}
	return pr.ID, true
}

// ApprovePairingAs approves code for a household member: the pairing's
// chat acts for principalID, which must be a member principal (multi-user
// phase 1). The caller checks the members registry; an approval with no
// principal (ApprovePairing) stays the owner, as before.
func (ps *PairingStorage) ApprovePairingAs(code, principalID string) error {
	pr, err := principal.Member(principalID)
	if err != nil {
		return fmt.Errorf("pairing principal: %w", err)
	}
	return ps.approvePairing(code, pr.ID)
}

// rowPrincipalSQL is a pairing row's principal in SQL: "owner" when the
// metadata names none, "" when it is not JSON.
const rowPrincipalSQL = `(CASE WHEN metadata IS NULL OR metadata = '' THEN 'owner'
	WHEN json_valid(metadata) THEN COALESCE(json_extract(metadata, '$.` + MetadataKeyPrincipal + `'), 'owner')
	ELSE '' END)`

// sqlExecer is *sql.DB or *sql.Tx.
type sqlExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// supersedeOtherPrincipals supersedes userID's approved pairings, other
// than keepCode, that act for a principal other than principalID ("" =
// the owner).
func supersedeOtherPrincipals(db sqlExecer, userID, keepCode, principalID string) error {
	if principalID == "" {
		principalID = principal.OwnerID
	}
	if _, err := db.Exec(`
		UPDATE telegram_pairings
		SET status = 'superseded', is_active = 0
		WHERE user_id = ? AND status = 'approved' AND code != ? AND `+rowPrincipalSQL+` != ?
	`, userID, keepCode, principalID); err != nil {
		return fmt.Errorf("supersede earlier pairings: %w", err)
	}
	return nil
}

// SupersedePrincipalPairings unpairs every chat paired for principalID:
// it supersedes ALL approved pairings of those users, older owner rows
// included, so no earlier pairing takes over (`conduit member disable`).
// It returns how many rows it changed.
func SupersedePrincipalPairings(db *sql.DB, principalID string) (int, error) {
	if _, err := principal.Member(principalID); err != nil {
		return 0, err
	}
	res, err := db.Exec(`
		UPDATE telegram_pairings
		SET status = 'superseded', is_active = 0
		WHERE status = 'approved' AND user_id IN (
			SELECT user_id FROM telegram_pairings WHERE status = 'approved' AND `+rowPrincipalSQL+` = ?)
	`, principalID)
	if err != nil {
		return 0, fmt.Errorf("supersede pairings: %w", err)
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// SupersedeMemberPairings opens the configured database and supersedes
// principalID's pairings (for `conduit member disable`).
func SupersedeMemberPairings(c *PairingCLIConfig, principalID string) (int, error) {
	db, err := c.openConfiguredDatabase()
	if err != nil {
		return 0, err
	}
	defer db.Close()
	return SupersedePrincipalPairings(db, principalID)
}

// RevokeUserPairings unpairs userID: every approved pairing of the user is
// superseded. It returns how many rows it changed.
func RevokeUserPairings(db *sql.DB, userID string) (int, error) {
	res, err := db.Exec(`UPDATE telegram_pairings SET status = 'superseded', is_active = 0
		WHERE user_id = ? AND status = 'approved'`, userID)
	if err != nil {
		return 0, fmt.Errorf("revoke pairings: %w", err)
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// PrincipalUserIDs returns the Telegram users (and so private chats)
// paired for principalID ("owner" or a member): users whose approved
// pairings all act for that principal. A user whose approved pairings
// disagree is left out, as their messages are dropped. Relay (multi-user
// phase 3) delivers its notices to these chats.
func PrincipalUserIDs(db *sql.DB, principalID string) ([]string, error) {
	pr, err := principal.Parse(principalID)
	if err != nil || !(pr.IsOwner() || pr.IsMember()) {
		return nil, fmt.Errorf("pairing principal %q: a chat is the owner or a member", principalID)
	}
	rows, err := db.Query(`
		SELECT DISTINCT p.user_id FROM telegram_pairings p
		WHERE p.status = 'approved' AND `+rowPrincipalSQLFor("p")+` = ?
		  AND NOT EXISTS (SELECT 1 FROM telegram_pairings q
			WHERE q.user_id = p.user_id AND q.status = 'approved' AND `+rowPrincipalSQLFor("q")+` != ?)
		ORDER BY p.user_id
	`, pr.ID, pr.ID)
	if err != nil {
		return nil, fmt.Errorf("read pairings: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// rowPrincipalSQLFor is rowPrincipalSQL for the table alias a.
func rowPrincipalSQLFor(a string) string {
	return strings.ReplaceAll(rowPrincipalSQL, "metadata", a+".metadata")
}

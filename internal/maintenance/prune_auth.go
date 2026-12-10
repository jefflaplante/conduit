package maintenance

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"time"

	"conduit/internal/database"
	"conduit/internal/housekeeping"
)

// tokens_prune and pairings_prune (owner decisions): revoked or expired
// client tokens 90 days after they stopped working, superseded Telegram
// pairing codes after 30 days. Both start as policy report; `conduit token
// prune --yes` and `conduit pairing prune --yes` apply them as owner
// commands. The deletion audit records token ids and a hash of each
// pairing code, never a Telegram user id.

const (
	TokenRetention   = 90 * 24 * time.Hour
	PairingRetention = 30 * 24 * time.Hour
)

// AuthPrune holds the two tasks' shared parts.
type AuthPrune struct {
	DB  *sql.DB
	Now func() time.Time
}

func (a *AuthPrune) now() time.Time {
	if a.Now != nil {
		return a.Now().UTC()
	}
	return time.Now().UTC()
}

// Tasks returns tokens_prune and pairings_prune.
func (a *AuthPrune) Tasks() []housekeeping.Task {
	return []housekeeping.Task{
		&housekeeping.FuncTask{S: housekeeping.Spec{
			Name:        "tokens_prune",
			Description: "Delete client tokens revoked (last used, else created) or expired more than 90 days ago",
			Touches:     []string{"gateway.db auth_tokens"}, Destructive: true, DryRun: true,
			Every: 7 * 24 * time.Hour, Policy: housekeeping.PolicyReport, Host: housekeeping.HostCLI,
		}, F: a.runTokens},
		&housekeeping.FuncTask{S: housekeeping.Spec{
			Name:        "pairings_prune",
			Description: "Delete superseded Telegram pairing codes created more than 30 days ago (approved and pending ones are kept)",
			Touches:     []string{"gateway.db telegram_pairings"}, Destructive: true, DryRun: true,
			Every: 7 * 24 * time.Hour, Policy: housekeeping.PolicyReport, Host: housekeeping.HostCLI,
		}, F: a.runPairings},
	}
}

// storedTime reads a timestamp column whatever the driver hands back: the
// canonical text layout, Go's time.String() (older binds), RFC 3339, or a
// time.Time.
func storedTime(v any) (time.Time, bool) {
	switch t := v.(type) {
	case time.Time:
		return t.UTC(), !t.IsZero()
	case string:
		return database.ParseStoredTime(t)
	case []byte:
		return database.ParseStoredTime(string(t))
	}
	return time.Time{}, false
}

// tokenPrunable is the token rule: expired before cutoff, or revoked
// (inactive) and last used (else created) before cutoff. A token whose
// times cannot be read is kept.
func tokenPrunable(active bool, created, expires, lastUsed any, cutoff time.Time) (string, bool) {
	if exp, ok := storedTime(expires); ok && exp.Before(cutoff) {
		return "expired", true
	}
	if active {
		return "", false
	}
	last, ok := storedTime(lastUsed)
	if !ok {
		last, ok = storedTime(created)
	}
	if ok && last.Before(cutoff) {
		return "revoked", true
	}
	return "", false
}

func (a *AuthPrune) runTokens(ctx context.Context, dryRun bool) housekeeping.Result {
	cutoff := a.now().Add(-TokenRetention)
	tx, err := a.DB.BeginTx(ctx, nil)
	if err != nil {
		return failed(err)
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT token_id, COALESCE(is_active, 1), created_at, expires_at, last_used_at FROM auth_tokens`)
	if err != nil {
		return failed(err)
	}
	var ids []string
	byReason := map[string]int{}
	total := 0
	for rows.Next() {
		var (
			id                        string
			active                    bool
			created, expires, lastUse any
		)
		if err := rows.Scan(&id, &active, &created, &expires, &lastUse); err != nil {
			rows.Close()
			return failed(err)
		}
		total++
		if reason, ok := tokenPrunable(active, created, expires, lastUse, cutoff); ok {
			ids = append(ids, id)
			byReason[reason]++
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return failed(err)
	}
	details := map[string]any{"tokens": total, "expired": byReason["expired"], "revoked": byReason["revoked"], "retention_days": int(TokenRetention.Hours() / 24)}
	if dryRun || len(ids) == 0 {
		verb := "would delete"
		if !dryRun {
			verb = "deleted"
		}
		return housekeeping.Result{OK: true, Details: details,
			Summary: fmt.Sprintf("%s %d of %d tokens (%d expired, %d revoked over %d days ago)", verb, len(ids), total, byReason["expired"], byReason["revoked"], int(TokenRetention.Hours()/24))}
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `DELETE FROM auth_tokens WHERE token_id = ?`, id); err != nil {
			return failed(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return failed(err)
	}
	return housekeeping.Result{OK: true, Details: details, Deleted: []housekeeping.Deletion{{Kind: "token", IDs: ids}},
		Summary: fmt.Sprintf("deleted %d of %d tokens (%d expired, %d revoked over %d days ago)", len(ids), total, byReason["expired"], byReason["revoked"], int(TokenRetention.Hours()/24))}
}

// PairingAuditID is how the deletion audit names a pairing code: a hash
// prefix, so the log holds neither the code nor the Telegram user id.
func PairingAuditID(code string) string {
	sum := sha256.Sum256([]byte(code))
	return "pairing_" + hex.EncodeToString(sum[:6])
}

func (a *AuthPrune) runPairings(ctx context.Context, dryRun bool) housekeeping.Result {
	cutoff := a.now().Add(-PairingRetention)
	tx, err := a.DB.BeginTx(ctx, nil)
	if err != nil {
		return failed(err)
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT code, created_at FROM telegram_pairings WHERE status = 'superseded'`)
	if err != nil {
		return failed(err)
	}
	var codes []string
	superseded := 0
	for rows.Next() {
		var (
			code    string
			created any
		)
		if err := rows.Scan(&code, &created); err != nil {
			rows.Close()
			return failed(err)
		}
		superseded++
		if t, ok := storedTime(created); ok && t.Before(cutoff) {
			codes = append(codes, code)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return failed(err)
	}
	details := map[string]any{"superseded": superseded, "retention_days": int(PairingRetention.Hours() / 24)}
	if dryRun || len(codes) == 0 {
		verb := "would delete"
		if !dryRun {
			verb = "deleted"
		}
		return housekeeping.Result{OK: true, Details: details,
			Summary: fmt.Sprintf("%s %d of %d superseded pairing codes", verb, len(codes), superseded)}
	}
	ids := make([]string, 0, len(codes))
	for _, c := range codes {
		if _, err := tx.ExecContext(ctx, `DELETE FROM telegram_pairings WHERE code = ? AND status = 'superseded'`, c); err != nil {
			return failed(err)
		}
		ids = append(ids, PairingAuditID(c))
	}
	if err := tx.Commit(); err != nil {
		return failed(err)
	}
	return housekeeping.Result{OK: true, Details: details, Deleted: []housekeeping.Deletion{{Kind: "pairing", IDs: ids}},
		Summary: fmt.Sprintf("deleted %d of %d superseded pairing codes", len(codes), superseded)}
}

func failed(err error) housekeeping.Result {
	return housekeeping.Result{OK: false, Summary: err.Error(), Err: err}
}

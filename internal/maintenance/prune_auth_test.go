package maintenance

import (
	"context"
	"database/sql"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"conduit/internal/database"
	"conduit/internal/housekeeping"
)

func newAuthDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", database.BuildDSN(filepath.Join(t.TempDir(), "gateway.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := database.ConfigureDatabase(db); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestTokensPrune(t *testing.T) {
	db := newAuthDB(t)
	now := time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC)
	old := now.Add(-100 * 24 * time.Hour)
	recent := now.Add(-10 * 24 * time.Hour)
	canon := database.FormatStoredTime
	rows := []struct {
		id                        string
		active                    bool
		created, expires, lastUse any
	}{
		{"tok_live", true, canon(old), nil, nil},                              // active, never expires: kept
		{"tok_expired_old", true, canon(old), old.String(), nil},              // expired 100 days ago (Go time.String bind)
		{"tok_expired_recent", true, canon(old), canon(recent), nil},          // expired 10 days ago: kept
		{"tok_revoked_old", false, canon(old), nil, nil},                      // revoked, created long ago
		{"tok_revoked_used", false, canon(old), nil, canon(recent)},           // revoked but used 10 days ago: kept
		{"tok_revoked_rfc", false, old.Format(time.RFC3339), nil, nil},        // RFC 3339
		{"tok_unreadable", false, "not a time", nil, nil},                     // unreadable: kept
		{"tok_future", true, canon(old), canon(now.Add(24 * time.Hour)), nil}, // not expired
	}
	for i, r := range rows {
		if _, err := db.Exec(`INSERT INTO auth_tokens (token_id, client_name, hashed_token, created_at, expires_at, last_used_at, is_active)
			VALUES (?, 'client-a', ?, ?, ?, ?, ?)`, r.id, "hash"+string(rune('a'+i)), r.created, r.expires, r.lastUse, r.active); err != nil {
			t.Fatal(err)
		}
	}
	a := &AuthPrune{DB: db, Now: func() time.Time { return now }}
	tokens := a.Tasks()[0]
	if s := tokens.Spec(); s.Policy != housekeeping.PolicyReport || !s.Destructive {
		t.Fatalf("spec = %+v", s)
	}
	res := tokens.Run(context.Background(), true)
	if !res.OK || len(res.Deleted) != 0 || !strings.Contains(res.Summary, "would delete 3 of 8") {
		t.Fatalf("dry = %+v", res)
	}
	res = tokens.Run(context.Background(), false)
	if !res.OK || len(res.Deleted) != 1 {
		t.Fatalf("apply = %+v", res)
	}
	got := append([]string(nil), res.Deleted[0].IDs...)
	sort.Strings(got)
	if strings.Join(got, ",") != "tok_expired_old,tok_revoked_old,tok_revoked_rfc" {
		t.Fatalf("deleted %v", got)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM auth_tokens`).Scan(&n); err != nil || n != 5 {
		t.Fatalf("left %d (%v)", n, err)
	}
}

func TestPairingsPrune(t *testing.T) {
	db := newAuthDB(t)
	now := time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC)
	old := database.FormatStoredTime(now.Add(-40 * 24 * time.Hour))
	recent := database.FormatStoredTime(now.Add(-5 * 24 * time.Hour))
	for _, r := range []struct{ code, status, created string }{
		{"CODE-A", "superseded", old},
		{"CODE-B", "superseded", recent},
		{"CODE-C", "approved", old},
		{"CODE-D", "pending", old},
	} {
		if _, err := db.Exec(`INSERT INTO telegram_pairings (code, user_id, created_at, expires_at, is_active, status) VALUES (?, '123456789', ?, ?, 0, ?)`,
			r.code, r.created, r.created, r.status); err != nil {
			t.Fatal(err)
		}
	}
	a := &AuthPrune{DB: db, Now: func() time.Time { return now }, AuditKey: func() []byte { return []byte("k") }}
	pairings := a.Tasks()[1]
	if res := pairings.Run(context.Background(), true); !res.OK || !strings.Contains(res.Summary, "would delete 1 of 2") {
		t.Fatalf("dry = %+v", res)
	}
	res := pairings.Run(context.Background(), false)
	if !res.OK || len(res.Deleted) != 1 || len(res.Deleted[0].IDs) != 1 || res.Deleted[0].IDs[0] != AuditRef([]byte("k"), "pairing", "CODE-A") {
		t.Fatalf("apply = %+v", res)
	}
	if strings.Contains(res.Deleted[0].IDs[0], "CODE") || strings.Contains(res.Deleted[0].IDs[0], "123456789") {
		t.Fatalf("audit id leaks the code or user: %s", res.Deleted[0].IDs[0])
	}
	var codes []string
	r, err := db.Query(`SELECT code FROM telegram_pairings ORDER BY code`)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for r.Next() {
		var c string
		r.Scan(&c)
		codes = append(codes, c)
	}
	if strings.Join(codes, ",") != "CODE-B,CODE-C,CODE-D" {
		t.Fatalf("left %v", codes)
	}
}

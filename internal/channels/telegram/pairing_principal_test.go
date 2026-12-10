package telegram

import (
	"strings"
	"testing"
	"time"

	"conduit/internal/principal"
)

func TestPairingPrincipalFromMetadata(t *testing.T) {
	member, _ := principal.Member("m_rex")
	cases := []struct {
		raw  string
		want principal.Principal
		ok   bool
	}{
		{"", principal.Owner, true},
		{"{}", principal.Owner, true},
		{`{"other":"x"}`, principal.Owner, true},
		{`{"principal":"owner"}`, principal.Owner, true},
		{`{"principal":"m_rex"}`, member, true},
		{`{"principal":"system"}`, principal.Principal{}, false},
		{`{"principal":""}`, principal.Principal{}, false},
		{`{"principal":"Owner"}`, principal.Principal{}, false},
		{`{"principal":"rex"}`, principal.Principal{}, false},
		{`{"principal":7}`, principal.Principal{}, false},
		{`{"principal":null}`, principal.Principal{}, false},
		{`not json`, principal.Principal{}, false},
		{`[]`, principal.Principal{}, false},
	}
	for _, c := range cases {
		got, err := pairingPrincipalFromMetadata(c.raw)
		if c.ok != (err == nil) || got != c.want {
			t.Errorf("%q: got %+v, %v; want %+v ok=%v", c.raw, got, err, c.want, c.ok)
		}
		if !c.ok && got.IsOwner() {
			t.Errorf("%q: a refused value resolved to the owner", c.raw)
		}
	}
}

func TestPairingPrincipal_ApprovedWithoutPrincipalIsOwner(t *testing.T) {
	pm, _ := setupTestPairingManager(t)
	const user = "123456789"
	code, err := pm.GeneratePairingCode(user)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pm.PairingPrincipal(user); err == nil {
		t.Fatal("a pending pairing resolved to a principal")
	}
	if err := pm.ApprovePairing(code); err != nil {
		t.Fatal(err)
	}
	got, err := pm.PairingPrincipal(user)
	if err != nil || !got.IsOwner() {
		t.Fatalf("approved legacy pairing = %+v, %v; want owner", got, err)
	}
	if _, err := pm.PairingPrincipal("987654321"); err == nil {
		t.Fatal("an unpaired user resolved to a principal")
	}
}

func TestPairingPrincipal_MemberAndNewestWins(t *testing.T) {
	pm, db := setupTestPairingManager(t)
	const user = "123456789"
	old := time.Now().Add(-2 * time.Hour).UTC().Format("2006-01-02 15:04:05")
	newer := time.Now().Add(-time.Hour).UTC().Format("2006-01-02 15:04:05")
	exp := time.Now().Add(time.Hour).UTC().Format("2006-01-02 15:04:05")
	for _, r := range []struct{ code, created, md string }{
		{"code-old", old, `{}`},
		{"code-new", newer, `{"principal":"m_rex"}`},
	} {
		if _, err := db.Exec(`INSERT INTO telegram_pairings (code, user_id, created_at, expires_at, is_active, status, metadata)
			VALUES (?, ?, ?, ?, 0, 'approved', ?)`, r.code, user, r.created, exp, r.md); err != nil {
			t.Fatal(err)
		}
	}
	// Phase 1 review (M3b): approved rows that name different principals
	// are refused rather than resolved by age; approvals now supersede the
	// other principal's rows, so this state only comes from a hand edit.
	got, err := pm.PairingPrincipal(user)
	if err == nil || got.IsOwner() {
		t.Fatalf("PairingPrincipal = %+v, %v; want a refusal", got, err)
	}
	if _, err := db.Exec(`UPDATE telegram_pairings SET status = 'superseded' WHERE code = 'code-old'`); err != nil {
		t.Fatal(err)
	}
	if got, err = pm.PairingPrincipal(user); err != nil || got.ID != "m_rex" {
		t.Fatalf("PairingPrincipal = %+v, %v; want member m_rex", got, err)
	}
	// Still paired: approval and principal are separate facts.
	if paired, err := pm.IsUserPaired(user); err != nil || !paired {
		t.Fatalf("IsUserPaired = %v, %v", paired, err)
	}
}

func TestPairingPrincipal_InvalidStoredValueIsRefused(t *testing.T) {
	pm, db := setupTestPairingManager(t)
	const user = "123456789"
	ts := time.Now().UTC().Format("2006-01-02 15:04:05")
	if _, err := db.Exec(`INSERT INTO telegram_pairings (code, user_id, created_at, expires_at, is_active, status, metadata)
		VALUES ('c1', ?, ?, ?, 0, 'approved', '{"principal":"system"}')`, user, ts, ts); err != nil {
		t.Fatal(err)
	}
	if got, err := pm.PairingPrincipal(user); err == nil || got.IsOwner() {
		t.Fatalf("invalid stored principal = %+v, %v; want an error", got, err)
	}
}

func TestPairingInfo_PrincipalLabel(t *testing.T) {
	cases := []struct {
		info PairingInfo
		want string
	}{
		{PairingInfo{Status: PairingStatusApproved}, "owner"},
		{PairingInfo{Status: PairingStatusApproved, Metadata: map[string]string{"principal": "m_rex"}}, "m_rex"},
		{PairingInfo{Status: PairingStatusApproved, Metadata: map[string]string{"principal": "system"}}, "invalid"},
		{PairingInfo{Status: PairingStatusApproved, Metadata: map[string]string{"principal": "bad"}}, "invalid"},
		{PairingInfo{Status: PairingStatusApproved, metadataInvalid: true}, "invalid"},
		{PairingInfo{Status: PairingStatusPending}, "-"},
		{PairingInfo{Status: PairingStatusSuperseded}, "-"},
	}
	for _, c := range cases {
		if got := c.info.PrincipalLabel(); got != c.want {
			t.Errorf("%+v: label %q, want %q", c.info, got, c.want)
		}
	}
}

func TestAdapterPairedPrincipal(t *testing.T) {
	// Pairing off: no principal model, the gateway's owner default applies.
	if id, ok := (&Adapter{}).pairedPrincipal("1"); !ok || id != "" {
		t.Fatalf("no pairing manager: %q, %v", id, ok)
	}
	pm, _ := setupTestPairingManager(t)
	a := &Adapter{pairingMgr: pm}
	if _, ok := a.pairedPrincipal("123456789"); ok {
		t.Fatal("an unpaired user's message was not dropped")
	}
	code, _ := pm.GeneratePairingCode("123456789")
	if err := pm.ApprovePairing(code); err != nil {
		t.Fatal(err)
	}
	if id, ok := a.pairedPrincipal("123456789"); !ok || id != "owner" {
		t.Fatalf("approved legacy pairing: %q, %v; want owner", id, ok)
	}
}

// Multi-user phase 1: a pairing approved for a member acts for that member,
// and disabling the member unpairs the chat.
func TestApprovePairingAsMemberAndSupersede(t *testing.T) {
	pm, db := setupTestPairingManager(t)
	ps := NewPairingStorage(db)
	const user = "123456789"
	code, err := pm.GeneratePairingCode(user)
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.ApprovePairingAs(code, "owner"); err == nil {
		t.Fatal("ApprovePairingAs accepted the owner")
	}
	if err := ps.ApprovePairingAs(code, "m_ana"); err != nil {
		t.Fatal(err)
	}
	got, err := pm.PairingPrincipal(user)
	if err != nil || got.ID != "m_ana" {
		t.Fatalf("member pairing = %+v, %v", got, err)
	}
	// An owner pairing of another user is untouched by the supersede.
	other, _ := pm.GeneratePairingCode("987654321")
	if err := pm.ApprovePairing(other); err != nil {
		t.Fatal(err)
	}
	n, err := SupersedePrincipalPairings(db, "m_ana")
	if err != nil || n != 1 {
		t.Fatalf("supersede = %d, %v", n, err)
	}
	if paired, _ := pm.IsUserPaired(user); paired {
		t.Fatal("a disabled member's chat is still paired")
	}
	if paired, _ := pm.IsUserPaired("987654321"); !paired {
		t.Fatal("the owner's pairing was superseded")
	}
	if _, err := SupersedePrincipalPairings(db, "owner"); err == nil {
		t.Fatal("supersede accepted the owner")
	}
}

// M3(b): converting a chat supersedes the user's earlier pairings for the
// other principal; disabling the member then leaves the chat unpaired (no
// older owner row takes over); disagreeing approved rows fail closed.
func TestPairingConversionAndRevoke(t *testing.T) {
	pm, db := setupTestPairingManager(t)
	ps := NewPairingStorage(db)
	const user = "555000111"
	code1, _ := pm.GeneratePairingCode(user)
	if err := pm.ApprovePairing(code1); err != nil {
		t.Fatal(err)
	}
	code2, err := pm.GeneratePairingCode(user)
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.ApprovePairingAs(code2, "m_ana"); err != nil {
		t.Fatal(err)
	}
	var approved int
	if err := db.QueryRow(`SELECT COUNT(*) FROM telegram_pairings WHERE user_id = ? AND status = 'approved'`, user).Scan(&approved); err != nil {
		t.Fatal(err)
	}
	if approved != 1 {
		t.Fatalf("%d approved rows after conversion, want 1", approved)
	}
	if got, err := pm.PairingPrincipal(user); err != nil || got.ID != "m_ana" {
		t.Fatalf("converted chat = %+v, %v", got, err)
	}
	if _, err := SupersedePrincipalPairings(db, "m_ana"); err != nil {
		t.Fatal(err)
	}
	if paired, _ := pm.IsUserPaired(user); paired {
		t.Fatal("an older owner pairing took over after the member was disabled")
	}

	// Rows that disagree (written by hand) are refused, not guessed.
	if _, err := db.Exec(`UPDATE telegram_pairings SET status = 'approved' WHERE user_id = ?`, user); err != nil {
		t.Fatal(err)
	}
	if _, err := pm.PairingPrincipal(user); err == nil {
		t.Fatal("disagreeing approved pairings resolved to a principal")
	}
	n, err := RevokeUserPairings(db, user)
	if err != nil || n != 2 {
		t.Fatalf("revoke = %d, %v", n, err)
	}
	if paired, _ := pm.IsUserPaired(user); paired {
		t.Fatal("revoked user still paired")
	}
}

// Phase 3: Relay finds a principal's chats; a user whose approved
// pairings disagree is nobody's.
func TestPrincipalUserIDs(t *testing.T) {
	_, db := setupTestPairingManager(t)
	exp := time.Now().Add(time.Hour).UTC().Format("2006-01-02 15:04:05")
	for _, r := range []struct{ code, user, status, md string }{
		{"c1", "111", "approved", ``},
		{"c2", "222", "approved", `{"principal":"m_rex"}`},
		{"c3", "333", "approved", `{"principal":"m_rex"}`},
		{"c4", "333", "approved", `{}`},
		{"c5", "444", "superseded", `{"principal":"m_rex"}`},
		{"c6", "555", "approved", `{"principal":"owner"}`},
	} {
		if _, err := db.Exec(`INSERT INTO telegram_pairings (code, user_id, created_at, expires_at, is_active, status, metadata)
			VALUES (?, ?, ?, ?, 0, ?, ?)`, r.code, r.user, exp, exp, r.status, r.md); err != nil {
			t.Fatal(err)
		}
	}
	for id, want := range map[string]string{"owner": "111,555", "m_rex": "222", "m_ana": ""} {
		got, err := PrincipalUserIDs(db, id)
		if err != nil || strings.Join(got, ",") != want {
			t.Errorf("%s: %v %v, want %s", id, got, err, want)
		}
	}
	if _, err := PrincipalUserIDs(db, "system"); err == nil {
		t.Error("system has chats")
	}
}

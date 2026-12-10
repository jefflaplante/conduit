package telegram

import (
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
	got, err := pm.PairingPrincipal(user)
	if err != nil || got.ID != "m_rex" || got.IsOwner() {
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

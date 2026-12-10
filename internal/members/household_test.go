package members

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestHouseholdDefaultsAndSwitches(t *testing.T) {
	var h *Household
	d := h.Effective()
	if !d.MemberNamesVisible || !d.RelayBetweenMembers || !d.RelayToOwner || d.OwnerName != DefaultOwnerName || d.RelayPerHour != DefaultRelayPerHour {
		t.Fatalf("defaults: %+v", d)
	}
	f := &File{}
	if err := f.SetHouseholdSwitch("member_names_visible", false); err != nil {
		t.Fatal(err)
	}
	// Relay between members needs names visible.
	if e := f.Household.Effective(); e.MemberNamesVisible || e.RelayBetweenMembers || !e.RelayToOwner {
		t.Fatalf("names off: %+v", e)
	}
	if err := f.SetHouseholdSwitch("nope", true); err == nil {
		t.Fatal("unknown switch accepted")
	}
	if err := f.SetOwnerName("Rex\x1b"); err == nil {
		t.Fatal("control character in owner name accepted")
	}
	if err := f.SetOwnerName("Rex"); err != nil || f.Household.Effective().OwnerName != "Rex" {
		t.Fatalf("owner name: %v %+v", err, f.Household)
	}
	if err := f.SetRelayPerHour(-1); err == nil {
		t.Fatal("negative rate accepted")
	}
}

func TestHouseholdFromRegistry(t *testing.T) {
	root := t.TempDir()
	s := NewStore(root)
	if s.HasHousehold() {
		t.Fatal("household without a registry")
	}
	if _, err := s.Household(); !errors.Is(err, ErrNoHousehold) {
		t.Fatalf("err = %v", err)
	}
	f := &File{}
	if _, err := f.Add("m_bo", "Bo", KindMember, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Add("m_ana", "Ana", KindMember, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	if err := f.SetSharing("m_ana", true); err != nil {
		t.Fatal(err)
	}
	if err := f.SetSharing("m_nobody", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetSharing unknown: %v", err)
	}
	if err := Save(Path(root), f); err != nil {
		t.Fatal(err)
	}
	v, err := s.Household()
	if err != nil || len(v.Members) != 2 || v.Members[0].ID != "m_ana" || !v.Members[0].Limits.Sharing || v.Members[1].Limits.Sharing {
		t.Fatalf("household %+v %v", v, err)
	}
	if !s.HasHousehold() {
		t.Fatal("no household with members")
	}
	if c := v.Members[0].SharedCaps(); c.MaxItems != DefaultMaxSharedItems || c.MaxItemBytes != DefaultMaxSharedItemBytes {
		t.Fatalf("caps %+v", c)
	}
	// A bad household block makes the registry unreadable (fail closed).
	raw := `{"version":1,"members":[{"id":"m_ana","display_name":"Ana","kind":"member","created_at":"2026-01-01T00:00:00Z"}],"household":{"relay_per_hour":-3}}`
	if _, err := parse([]byte(raw)); err == nil || !strings.Contains(err.Error(), "relay_per_hour") {
		t.Fatalf("bad household accepted: %v", err)
	}
}

// Review M2: bidi overrides, isolates and zero-width characters cannot be
// part of a display name or the owner's name (they could reorder an
// approval prompt or a notice).
func TestDisplayNameRefusesFormatCharacters(t *testing.T) {
	for _, name := range []string{"Ana\u202e", "\u2066Bo", "C\u200by", "\ufeffDee"} {
		f := &File{}
		if _, err := f.Add("m_x", name, KindMember, time.Now(), nil); err == nil {
			t.Errorf("display name %q accepted", name)
		}
		if err := f.SetOwnerName(name); err == nil {
			t.Errorf("owner name %q accepted", name)
		}
	}
}

// Review L2: a member's relay requests are counted in their usage ledger,
// so a restart does not reset the hourly limit.
func TestAdmitRelayPersists(t *testing.T) {
	root := t.TempDir()
	f := &File{}
	m, err := f.Add("m_ana", "Ana", KindMember, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := Save(Path(root), f); err != nil {
		t.Fatal(err)
	}
	s := NewStore(root)
	for i := 0; i < 3; i++ {
		if err := s.AdmitRelay(m, 3); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AdmitRelay(m, 3); !errors.Is(err, ErrRelayRate) {
		t.Fatalf("fourth relay: %v", err)
	}
	if err := NewStore(root).AdmitRelay(m, 3); !errors.Is(err, ErrRelayRate) {
		t.Fatalf("a new store forgot the count: %v", err)
	}
	later := NewStore(root)
	later.SetClock(func() time.Time { return time.Now().Add(2 * time.Hour) })
	if err := later.AdmitRelay(m, 3); err != nil {
		t.Fatalf("an hour later: %v", err)
	}
}

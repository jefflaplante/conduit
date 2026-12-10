package members

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func addMember(t *testing.T, root, id, name string) {
	t.Helper()
	f, err := Load(Path(root))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Add(id, name, KindMember, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), nil); err != nil {
		t.Fatal(err)
	}
	if err := Save(Path(root), f); err != nil {
		t.Fatal(err)
	}
}

func TestLoadMissingCreatesNothing(t *testing.T) {
	root := t.TempDir()
	f, err := Load(Path(root))
	if err != nil || len(f.Members) != 0 {
		t.Fatalf("Load = %v, %v", f, err)
	}
	s := NewStore(root)
	if s.Any() {
		t.Fatal("Any with no registry")
	}
	if _, err := s.Check("m_ana"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Check = %v", err)
	}
	if _, err := os.Stat(Dir(root)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("members dir created on read: %v", err)
	}
	var nilStore *Store
	if nilStore.Any() {
		t.Fatal("nil store has members")
	}
}

func TestSaveModesAndRoundTrip(t *testing.T) {
	root := t.TempDir()
	addMember(t, root, "m_ana", "Ana")
	info, err := os.Stat(Path(root))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("registry mode %v", info.Mode().Perm())
	}
	dinfo, _ := os.Stat(Dir(root))
	if dinfo.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", dinfo.Mode().Perm())
	}
	f, err := Load(Path(root))
	if err != nil {
		t.Fatal(err)
	}
	m, ok := f.Get("m_ana")
	if !ok || m.DisplayName != "Ana" || m.Kind != KindMember {
		t.Fatalf("got %+v %v", m, ok)
	}
	if _, err := f.Add("m_ana", "Ana", "", time.Now(), nil); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate add = %v", err)
	}
}

func TestAddValidation(t *testing.T) {
	f := &File{}
	now := time.Now()
	for _, tc := range []struct{ id, name, kind string }{
		{"owner", "X", ""},
		{"m_Bad", "X", ""},
		{"m_ok", "", ""},
		{"m_ok", "line\nbreak", ""},
		{"m_ok", strings.Repeat("x", 65), ""},
		{"m_ok", "X", "admin"},
		{"m_ok", "X", KindGuest}, // guest without expiry
	} {
		if _, err := f.Add(tc.id, tc.name, tc.kind, now, nil); err == nil {
			t.Errorf("Add(%q,%q,%q) accepted", tc.id, tc.name, tc.kind)
		}
	}
	if id, err := IDFromSlug("ana"); err != nil || id != "m_ana" {
		t.Fatalf("IDFromSlug = %q %v", id, err)
	}
	if _, err := IDFromSlug("../x"); err == nil {
		t.Fatal("IDFromSlug accepted a path")
	}
}

func TestStoreSeesDisableFromAnotherWriter(t *testing.T) {
	root := t.TempDir()
	addMember(t, root, "m_ana", "Ana")
	s := NewStore(root)
	if _, err := s.Check("m_ana"); err != nil {
		t.Fatal(err)
	}
	if !s.Any() {
		t.Fatal("Any false with a member")
	}
	// Another process (the CLI) disables the member.
	f, _ := Load(Path(root))
	if err := f.SetDisabled("m_ana", true, time.Now()); err != nil {
		t.Fatal(err)
	}
	// Make sure the stamp differs even on coarse-mtime filesystems.
	f.Members[0].DisplayName = "Ana B"
	if err := Save(Path(root), f); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(Path(root), future, future)
	if _, err := s.Check("m_ana"); !errors.Is(err, ErrDisabled) {
		t.Fatalf("Check after disable = %v", err)
	}
}

func TestStoreUnreadableFailsClosed(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(Dir(root), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(Path(root), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := NewStore(root)
	if !s.Any() {
		t.Fatal("unreadable registry must count as having members")
	}
	if _, err := s.Check("m_ana"); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("Check = %v", err)
	}
}

func TestExpiry(t *testing.T) {
	root := t.TempDir()
	f := &File{}
	exp := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	if _, err := f.Add("m_guest", "Guest", KindGuest, exp.Add(-time.Hour), &exp); err != nil {
		t.Fatal(err)
	}
	if err := Save(Path(root), f); err != nil {
		t.Fatal(err)
	}
	s := NewStore(root)
	s.SetClock(func() time.Time { return exp.Add(-time.Minute) })
	if _, err := s.Check("m_guest"); err != nil {
		t.Fatal(err)
	}
	s.SetClock(func() time.Time { return exp })
	if _, err := s.Check("m_guest"); !errors.Is(err, ErrExpired) {
		t.Fatalf("Check after expiry = %v", err)
	}
}

func TestAdmitTurnLimits(t *testing.T) {
	root := t.TempDir()
	s := NewStore(root)
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return now })
	m := Member{ID: "m_ana", Limits: Limits{DailyUSD: 1, MonthlyUSD: 1.5, MaxTurnsPerHour: 2, Models: []string{"sonnet"}}}

	if err := s.AdmitTurn(m, "claude-opus-4"); !errors.Is(err, ErrModel) {
		t.Fatalf("model = %v", err)
	}
	if err := s.AdmitTurn(m, "claude-sonnet-4-6"); err != nil {
		t.Fatal(err)
	}
	if err := s.AdmitTurn(m, "claude-sonnet-4-6"); err != nil {
		t.Fatal(err)
	}
	if err := s.AdmitTurn(m, "claude-sonnet-4-6"); !errors.Is(err, ErrTurnRate) {
		t.Fatalf("rate = %v", err)
	}
	now = now.Add(61 * time.Minute)
	if err := s.AddCost("m_ana", 1.0); err != nil {
		t.Fatal(err)
	}
	if err := s.AdmitTurn(m, "claude-sonnet-4-6"); !errors.Is(err, ErrDailyBudget) {
		t.Fatalf("daily = %v", err)
	}
	info, err := os.Stat(filepath.Join(s.MemberDir("m_ana"), usageFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("ledger %v %v", info, err)
	}
	now = now.Add(24 * time.Hour) // next day, same month
	if err := s.AddCost("m_ana", 0.6); err != nil {
		t.Fatal(err)
	}
	if err := s.AdmitTurn(m, "claude-sonnet-4-6"); !errors.Is(err, ErrMonthlyBudget) {
		t.Fatalf("monthly = %v", err)
	}
	if l := s.Ledger("m_ana"); l.DayUSD != 0.6 || l.MonthUSD != 1.6 {
		t.Fatalf("ledger %+v", l)
	}
	now = time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	if err := s.AdmitTurn(m, "claude-sonnet-4-6"); err != nil {
		t.Fatalf("new month = %v", err)
	}
}

func TestAdmitToolQuota(t *testing.T) {
	s := NewStore(t.TempDir())
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return now })
	m := Member{ID: "m_ana", Limits: Limits{WebSearchPerDay: 2}}
	for i := 0; i < 2; i++ {
		if err := s.AdmitTool(m, "WebSearch"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AdmitTool(m, "WebSearch"); !errors.Is(err, ErrToolQuota) {
		t.Fatalf("quota = %v", err)
	}
	if err := s.AdmitTool(m, "WebFetch"); err != nil {
		t.Fatalf("unquota'd tool = %v", err)
	}
	now = now.Add(24 * time.Hour)
	if err := s.AdmitTool(m, "WebSearch"); err != nil {
		t.Fatalf("next day = %v", err)
	}
}

func TestAuditRoundTripAndNoContentFields(t *testing.T) {
	dir := t.TempDir()
	a := NewAuditor(filepath.Join(dir, "logs"))
	if _, err := os.Stat(a.Path()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("auditor created a file before any event")
	}
	_ = a.Record(Event{Event: EventTurnStart, Principal: "m_ana", SessionKey: "s1"})
	_ = a.Record(Event{Event: EventTool, Principal: "m_bo", Tool: "WebSearch", OK: Bool(true)})
	evs, err := ReadAudit(a.Path(), "m_ana")
	if err != nil || len(evs) != 1 || evs[0].SessionKey != "s1" {
		t.Fatalf("ReadAudit = %+v %v", evs, err)
	}
	all, _ := ReadAudit(a.Path(), "")
	if len(all) != 2 {
		t.Fatalf("all = %d", len(all))
	}
	info, _ := os.Stat(a.Path())
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("audit mode %v", info.Mode().Perm())
	}
	var nilA *Auditor
	if err := nilA.Record(Event{}); err != nil {
		t.Fatal(err)
	}
}

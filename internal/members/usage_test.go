package members

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// tryAdmit admits a turn of m on model without waiting.
func tryAdmit(s *Store, m Member, model string) (func(), error) {
	_, _, release, err := s.AdmitTurn(context.Background(), m.ID, func() (Member, Route, error) { return m, Route{Model: model}, nil }, TurnWait{})
	return release, err
}

func admit(t *testing.T, s *Store, m Member, model string) func() {
	t.Helper()
	release, err := tryAdmit(s, m, model)
	if err != nil {
		t.Fatalf("AdmitTurn: %v", err)
	}
	return release
}

func TestAdmitTurnLimits(t *testing.T) {
	root := t.TempDir()
	s := NewStore(root)
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return now })
	m := Member{ID: "m_ana", Limits: Limits{DailyUSD: 1, MonthlyUSD: 1.5, MaxTurnsPerHour: 2, Models: []string{"sonnet"}, TurnReserveUSD: 0.1}}

	if _, err := tryAdmit(s, m, "claude-opus-4"); !errors.Is(err, ErrModel) {
		t.Fatalf("model = %v", err)
	}
	release := admit(t, s, m, "claude-sonnet-4-6")
	// One running turn per member, whatever the session.
	if _, err := tryAdmit(s, m, "claude-sonnet-4-6"); !errors.Is(err, ErrBusy) {
		t.Fatalf("second concurrent turn = %v", err)
	}
	release()
	release() // idempotent
	admit(t, s, m, "claude-sonnet-4-6")()
	if _, err := tryAdmit(s, m, "claude-sonnet-4-6"); !errors.Is(err, ErrTurnRate) {
		t.Fatalf("rate = %v", err)
	}
	now = now.Add(61 * time.Minute)
	// Reserve: 0.95 recorded + 0.10 reserve > 1.00.
	if err := s.AddCost("m_ana", 0.95); err != nil {
		t.Fatal(err)
	}
	if _, err := tryAdmit(s, m, "claude-sonnet-4-6"); !errors.Is(err, ErrDailyBudget) {
		t.Fatalf("daily with reserve = %v", err)
	}
	info, err := os.Stat(filepath.Join(s.MemberDir("m_ana"), usageFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("ledger %v %v", info, err)
	}
	now = now.Add(24 * time.Hour) // next day, same month
	if err := s.AddCost("m_ana", 0.5); err != nil {
		t.Fatal(err)
	}
	if _, err := tryAdmit(s, m, "claude-sonnet-4-6"); !errors.Is(err, ErrMonthlyBudget) {
		t.Fatalf("monthly = %v", err)
	}
	if l, _ := s.Ledger("m_ana"); l.DayUSD != 0.5 || l.MonthUSD != 1.45 {
		t.Fatalf("ledger %+v", l)
	}
	now = time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	admit(t, s, m, "claude-sonnet-4-6")()
}

func TestOverBudgetCountsTheRunningTurn(t *testing.T) {
	s := NewStore(t.TempDir())
	m := Member{ID: "m_ana", Limits: Limits{DailyUSD: 1, MonthlyUSD: 10}}
	if err := s.AddCost("m_ana", 0.6); err != nil {
		t.Fatal(err)
	}
	if s.OverBudget(m, 0.3) {
		t.Fatal("0.9 of 1.0 is not over")
	}
	if !s.OverBudget(m, 0.4) {
		t.Fatal("1.0 of 1.0 must stop the loop")
	}
}

// Counters live in the ledger: a new Store (a restart) keeps them.
func TestCountersSurviveRestart(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	m := Member{ID: "m_ana", Limits: Limits{MaxTurnsPerHour: 1, WebSearchPerDay: 1}}
	s := NewStore(root)
	s.SetClock(func() time.Time { return now })
	admit(t, s, m, "x")()
	if err := s.AdmitTool(m, "WebSearch"); err != nil {
		t.Fatal(err)
	}
	s2 := NewStore(root)
	s2.SetClock(func() time.Time { return now })
	if _, err := tryAdmit(s2, m, "x"); !errors.Is(err, ErrTurnRate) || !strings.Contains(err.Error(), "try again in 60 minutes") {
		t.Fatalf("turn rate after restart = %v", err)
	}
	if err := s2.AdmitTool(m, "WebSearch"); !errors.Is(err, ErrToolQuota) {
		t.Fatalf("search quota after restart = %v", err)
	}
	// Steered messages count too.
	s3 := NewStore(t.TempDir())
	s3.SetClock(func() time.Time { return now })
	if err := s3.AdmitSteer(m); err != nil {
		t.Fatal(err)
	}
	if _, err := tryAdmit(s3, m, "x"); !errors.Is(err, ErrTurnRate) {
		t.Fatalf("steer not counted: %v", err)
	}
}

func TestLedgerFailsClosed(t *testing.T) {
	m := Member{ID: "m_ana"}

	// A brand-new member with no file is fine, and the file is created.
	root := t.TempDir()
	s := NewStore(root)
	admit(t, s, m, "x")()
	if _, err := os.Stat(filepath.Join(s.MemberDir("m_ana"), usageFile)); err != nil {
		t.Fatalf("ledger not created at first admission: %v", err)
	}

	// Missing ledger for a member with turns in the audit: refused.
	root = t.TempDir()
	a := NewAuditor(filepath.Join(root, "logs"))
	if err := a.Record(Event{Event: EventTurnStart, Principal: "m_ana"}); err != nil {
		t.Fatal(err)
	}
	if _, err := tryAdmit(NewStore(root), m, "x"); !errors.Is(err, ErrLedgerMissing) {
		t.Fatalf("missing ledger with history = %v", err)
	}

	// Corrupt ledger: refused, and cost cannot be recorded.
	root = t.TempDir()
	s = NewStore(root)
	if err := os.MkdirAll(s.MemberDir("m_ana"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.MemberDir("m_ana"), usageFile), []byte("{nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := tryAdmit(s, m, "x"); !errors.Is(err, ErrLedgerUnreadable) {
		t.Fatalf("corrupt ledger = %v", err)
	}
}

func TestLedgerWriteFailureRefusesUntilFixed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	root := t.TempDir()
	s := NewStore(root)
	m := Member{ID: "m_ana"}
	admit(t, s, m, "x")()
	dir := s.MemberDir("m_ana")
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := s.AddCost("m_ana", 0.5); !errors.Is(err, ErrLedgerWrite) {
		t.Fatalf("AddCost on a read-only dir = %v", err)
	}
	if _, err := tryAdmit(s, m, "x"); !errors.Is(err, ErrLedgerWrite) {
		t.Fatalf("turn after a failed write = %v", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	admit(t, s, m, "x")()
	raw, _ := os.ReadFile(filepath.Join(dir, usageFile))
	if !strings.Contains(string(raw), `"day_usd":0.5`) {
		t.Fatalf("spend was lost: %s", raw)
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

func TestRemovedIDsAreNeverReused(t *testing.T) {
	root := t.TempDir()
	addMember(t, root, "m_ana", "Ana")
	f, _ := Load(Path(root))
	if err := f.Remove("m_ana", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := Save(Path(root), f); err != nil {
		t.Fatal(err)
	}
	f, err := Load(Path(root))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Add("m_ana", "Another Ana", KindMember, time.Now(), nil); !errors.Is(err, ErrRemoved) {
		t.Fatalf("re-adding a removed id = %v", err)
	}
	if _, err := NewStore(root).Check("m_ana"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removed member still acts: %v", err)
	}
}

func TestAuditRefusalsRateLimitedAndRotated(t *testing.T) {
	dir := t.TempDir()
	a := NewAuditor(dir)
	t0 := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 100; i++ {
		_ = a.Record(Event{Time: t0.Add(time.Duration(i) * time.Millisecond), Event: EventToolRefused, Principal: "m_ana", Tool: "Bash"})
	}
	_ = a.Record(Event{Time: t0.Add(time.Second), Event: EventTurnStart, Principal: "m_ana"}) // not a refusal: always written
	_ = a.Record(Event{Time: t0.Add(2 * time.Minute), Event: EventToolRefused, Principal: "m_ana", Tool: "Bash"})
	evs, err := ReadAudit(a.Path(), "m_ana")
	if err != nil {
		t.Fatal(err)
	}
	refused, suppressed := 0, 0
	for _, e := range evs {
		switch e.Event {
		case EventToolRefused:
			refused++
		case EventSuppressed:
			suppressed = e.Count
		}
	}
	if refused != refusalBurst+1 || suppressed != 100-refusalBurst {
		t.Fatalf("refused lines %d, suppressed %d", refused, suppressed)
	}

	// Rotation keeps auditGenerations old files.
	for i := 1; i <= auditGenerations+2; i++ {
		if err := os.WriteFile(a.Path(), make([]byte, auditMaxBytes), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = a.Record(Event{Event: EventTurnStart, Principal: "m_ana"})
	}
	for i := 1; i <= auditGenerations; i++ {
		if _, err := os.Stat(a.Path() + "." + string(rune('0'+i))); err != nil {
			t.Fatalf("generation %d missing: %v", i, err)
		}
	}
	if _, err := os.Stat(a.Path() + "." + string(rune('0'+auditGenerations+1))); err == nil {
		t.Fatal("more generations kept than the limit")
	}
}

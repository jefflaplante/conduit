package members

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Limit refusals (errors.Is-comparable). Their text is shown to the member.
var (
	ErrDailyBudget   = errors.New("today's budget for this member is used up")
	ErrMonthlyBudget = errors.New("this month's budget for this member is used up")
	ErrTurnRate      = errors.New("too many turns in the last hour")
	ErrModel         = errors.New("that model is not available to this member")
	ErrToolQuota     = errors.New("today's limit for this tool is used up")
)

// usageFile is <member dir>/usage.json: the spend ledger (design 5.2).
const usageFile = "usage.json"

// Ledger is a member's persisted spend, in UTC calendar periods.
type Ledger struct {
	Day      string  `json:"day"` // 2006-01-02
	DayUSD   float64 `json:"day_usd"`
	Month    string  `json:"month"` // 2006-01
	MonthUSD float64 `json:"month_usd"`
}

// roll resets the periods that ended before now.
func (l *Ledger) roll(now time.Time) {
	day, month := now.UTC().Format("2006-01-02"), now.UTC().Format("2006-01")
	if l.Day != day {
		l.Day, l.DayUSD = day, 0
	}
	if l.Month != month {
		l.Month, l.MonthUSD = month, 0
	}
}

// maxTrackedTurns bounds the per-member turn window whatever the limit.
const maxTrackedTurns = 1000

type usageState struct {
	turns    map[string][]time.Time    // member → turn starts in the last hour
	toolDay  map[string]string         // member → UTC day of toolUses
	toolUses map[string]map[string]int // member → tool → calls today
}

func newUsageState() usageState {
	return usageState{
		turns:    make(map[string][]time.Time),
		toolDay:  make(map[string]string),
		toolUses: make(map[string]map[string]int),
	}
}

func (s *Store) ledgerPath(id string) string { return filepath.Join(s.MemberDir(id), usageFile) }

// readLedgerLocked reads a member's ledger; a missing or unreadable file is
// an empty ledger rolled to now (callers hold s.mu).
func (s *Store) readLedgerLocked(id string, now time.Time) Ledger {
	var l Ledger
	if raw, err := os.ReadFile(s.ledgerPath(id)); err == nil {
		_ = json.Unmarshal(raw, &l)
	}
	l.roll(now)
	return l
}

// Ledger returns member id's spend so far in the current periods.
func (s *Store) Ledger(id string) Ledger {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readLedgerLocked(id, s.now())
}

// AdmitTurn checks a member turn against its limits before any model call:
// the model, the hourly turn rate and the daily and monthly budgets. An
// admitted turn counts toward the hourly rate.
func (s *Store) AdmitTurn(m Member, model string) error {
	lim := m.Limits.Effective()
	if !lim.ModelAllowed(model) {
		return fmt.Errorf("%w (%s)", ErrModel, model)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	l := s.readLedgerLocked(m.ID, now)
	if l.DayUSD >= lim.DailyUSD {
		return fmt.Errorf("%w ($%.2f of $%.2f)", ErrDailyBudget, l.DayUSD, lim.DailyUSD)
	}
	if l.MonthUSD >= lim.MonthlyUSD {
		return fmt.Errorf("%w ($%.2f of $%.2f)", ErrMonthlyBudget, l.MonthUSD, lim.MonthlyUSD)
	}
	cutoff := now.Add(-time.Hour)
	kept := s.usage.turns[m.ID][:0]
	for _, t := range s.usage.turns[m.ID] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= lim.MaxTurnsPerHour {
		s.usage.turns[m.ID] = kept
		return fmt.Errorf("%w (%d)", ErrTurnRate, lim.MaxTurnsPerHour)
	}
	if len(kept) >= maxTrackedTurns {
		kept = kept[len(kept)-maxTrackedTurns+1:]
	}
	s.usage.turns[m.ID] = append(kept, now)
	return nil
}

// AddCost records usd spent by member id's turn in its ledger, creating the
// member's directory (0700) and ledger (0600) on first use.
func (s *Store) AddCost(id string, usd float64) error {
	if usd <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	l := s.readLedgerLocked(id, now)
	l.DayUSD += usd
	l.MonthUSD += usd
	if err := os.MkdirAll(s.MemberDir(id), 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(l)
	if err != nil {
		return err
	}
	tmp := s.ledgerPath(id) + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.ledgerPath(id))
}

// toolQuota is the per-day call limit for tool in lim, 0 = none.
func toolQuota(lim Limits, tool string) int {
	if tool == "WebSearch" {
		return lim.WebSearchPerDay
	}
	return 0
}

// AdmitTool counts one call of tool by member m today and refuses it once
// the tool's daily quota is reached (WebSearch: web_search_per_day; the
// search key and its quota are the owner's).
func (s *Store) AdmitTool(m Member, tool string) error {
	quota := toolQuota(m.Limits.Effective(), tool)
	if quota == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	day := s.now().UTC().Format("2006-01-02")
	if s.usage.toolDay[m.ID] != day {
		s.usage.toolDay[m.ID] = day
		s.usage.toolUses[m.ID] = make(map[string]int)
	}
	if s.usage.toolUses[m.ID][tool] >= quota {
		return fmt.Errorf("%w (%s: %d a day)", ErrToolQuota, tool, quota)
	}
	s.usage.toolUses[m.ID][tool]++
	return nil
}

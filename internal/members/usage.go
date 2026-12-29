package members

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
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
	ErrBusy          = errors.New("another conversation of this member is still running; try again when it has finished")
	ErrRelayRate     = errors.New("too many messages in the last hour; try again later")
	ErrEntityRate    = errors.New("too many device commands in the last hour; try again later")
)

// Ledger refusals: the spend ledger cannot be trusted, so the member's
// turns stop until the operator fixes it (fail closed). They are logged
// and audited for the owner; the member is told only that the assistant is
// unavailable.
var (
	ErrLedgerMissing    = errors.New("member spend ledger is missing although the member has used the assistant before")
	ErrLedgerUnreadable = errors.New("member spend ledger cannot be read")
	ErrLedgerWrite      = errors.New("member spend ledger cannot be written")
)

// usageFile is <member dir>/usage.json: the spend ledger and the counters
// behind the rate limits (design 5.2), so a restart resets none of them.
const usageFile = "usage.json"

// Ledger is a member's persisted spend and counters, in UTC periods.
type Ledger struct {
	Day      string  `json:"day"` // 2006-01-02
	DayUSD   float64 `json:"day_usd"`
	Month    string  `json:"month"` // 2006-01
	MonthUSD float64 `json:"month_usd"`
	// Turns holds the start times (unix seconds) of the turns of the last
	// hour, for max_turns_per_hour; never longer than that limit.
	Turns []int64 `json:"turns,omitempty"`
	// ToolDay and ToolUses count quota'd tool calls on ToolDay.
	ToolDay  string         `json:"tool_day,omitempty"`
	ToolUses map[string]int `json:"tool_uses,omitempty"`
	// Relays holds the times (unix seconds) of the member's Relay
	// requests of the last hour (phase 3), refused ones included.
	Relays []int64 `json:"relays,omitempty"`
	// EntityCmds holds the times (unix seconds) of the member's device
	// commands of the last hour (phase 4), taps and the agent's.
	EntityCmds []int64 `json:"entity_cmds,omitempty"`
	// AreaSeen are the entities an area grant of the member has covered
	// (phase 4), so a device that newly falls under one (moved into the
	// area, or a new device) is reported once. Bounded by maxAreaSeen.
	AreaSeen []string `json:"area_seen,omitempty"`
}

// maxAreaSeen bounds Ledger.AreaSeen; the oldest are forgotten first.
const maxAreaSeen = 2048

// roll resets the periods that ended before now and drops turn times
// older than an hour.
func (l *Ledger) roll(now time.Time) {
	day, month := now.UTC().Format("2006-01-02"), now.UTC().Format("2006-01")
	if l.Day != day {
		l.Day, l.DayUSD = day, 0
	}
	if l.Month != month {
		l.Month, l.MonthUSD = month, 0
	}
	if l.ToolDay != day {
		l.ToolDay, l.ToolUses = day, nil
	}
	cutoff := now.Add(-time.Hour).Unix()
	kept := l.Turns[:0]
	for _, t := range l.Turns {
		if t > cutoff {
			kept = append(kept, t)
		}
	}
	l.Turns = kept
	keptRelays := l.Relays[:0]
	for _, t := range l.Relays {
		if t > cutoff {
			keptRelays = append(keptRelays, t)
		}
	}
	l.Relays = keptRelays
	keptCmds := l.EntityCmds[:0]
	for _, t := range l.EntityCmds {
		if t > cutoff {
			keptCmds = append(keptCmds, t)
		}
	}
	l.EntityCmds = keptCmds
}

// usageState is the in-memory side of the ledgers (guarded by Store.mu).
// A loaded ledger is the source of truth for this process; the file is
// written after every change.
type usageState struct {
	ledgers map[string]*Ledger
	dirty   map[string]bool // last write failed: refuse until one succeeds
	// slots holds the running-turn slot of each member with a turn in
	// flight, with the turns waiting for it (turn_wait.go).
	slots map[string]*turnSlot
}

func newUsageState() usageState {
	return usageState{ledgers: map[string]*Ledger{}, dirty: map[string]bool{}, slots: map[string]*turnSlot{}}
}

func (s *Store) ledgerPath(id string) string { return filepath.Join(s.MemberDir(id), usageFile) }

// ledgerLocked returns member id's ledger, loading it on first use. A
// missing file is a fresh ledger only for a member with no recorded turns;
// otherwise, and for a file that cannot be read or parsed, it refuses. A
// ledger whose last write failed must be written first. Callers hold s.mu.
func (s *Store) ledgerLocked(id string, now time.Time) (*Ledger, error) {
	l, ok := s.usage.ledgers[id]
	if !ok {
		raw, err := os.ReadFile(s.ledgerPath(id))
		switch {
		case err == nil:
			l = &Ledger{}
			if err := json.Unmarshal(raw, l); err != nil {
				return nil, fmt.Errorf("%w (%s): %v", ErrLedgerUnreadable, id, err)
			}
		case errors.Is(err, os.ErrNotExist):
			if s.hadTurns(id) {
				return nil, fmt.Errorf("%w (%s)", ErrLedgerMissing, id)
			}
			l = &Ledger{}
			s.usage.dirty[id] = true // create the file now, so a later loss is noticed
		default:
			return nil, fmt.Errorf("%w (%s): %v", ErrLedgerUnreadable, id, err)
		}
		s.usage.ledgers[id] = l
	}
	l.roll(now)
	if s.usage.dirty[id] {
		if err := s.writeLedgerLocked(id, l); err != nil {
			return nil, err
		}
	}
	return l, nil
}

// writeLedgerLocked persists l (0600 in a 0700 member dir, atomic rename).
// A failure marks the ledger dirty: the member's turns are refused until a
// later write succeeds.
func (s *Store) writeLedgerLocked(id string, l *Ledger) error {
	err := func() error {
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
	}()
	if err != nil {
		s.usage.dirty[id] = true
		return fmt.Errorf("%w (%s): %v", ErrLedgerWrite, id, err)
	}
	delete(s.usage.dirty, id)
	return nil
}

// hadTurns reports whether the audit log records a turn of member id; it
// is read only when the ledger file is missing. An unreadable log counts
// as yes (fail closed).
func (s *Store) hadTurns(id string) bool {
	evs, err := ReadAudit(filepath.Join(s.root, "logs", AuditFile), id)
	if err != nil {
		return true
	}
	for _, e := range evs {
		if e.Event == EventTurnStart {
			return true
		}
	}
	return false
}

// Ledger returns member id's ledger in the current periods.
func (s *Store) Ledger(id string) (Ledger, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, err := s.ledgerLocked(id, s.now())
	if err != nil {
		return Ledger{}, err
	}
	return *l, nil
}

// ReadLedger reads member id's ledger under dataRoot in the current
// periods, for the CLI: it writes nothing, so it cannot race the gateway
// that owns the file. found is false when there is no ledger yet.
func ReadLedger(dataRoot, id string, now time.Time) (l Ledger, found bool, err error) {
	raw, err := os.ReadFile(filepath.Join(Dir(dataRoot), id, usageFile))
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return Ledger{}, false, fmt.Errorf("%w (%s): %v", ErrLedgerUnreadable, id, err)
	default:
		if err := json.Unmarshal(raw, &l); err != nil {
			return Ledger{}, false, fmt.Errorf("%w (%s): %v", ErrLedgerUnreadable, id, err)
		}
		found = true
	}
	l.roll(now)
	return l, found, nil
}

// Route is what a member's turn runs on.
type Route struct {
	Model string
	// Free says the model is known to cost nothing (a model server of the
	// household's own). The budgets then neither refuse the turn nor set
	// anything aside for it; every other limit applies.
	Free bool
}

// AdmitTurn admits one turn of member id before any model call: the checks
// of checkTurn, then the member's single running-turn slot (across
// all sessions), waiting for it as w allows, then the same checks again on
// what the registry says now. Only then does the turn count toward the
// hourly rate. An admitted turn holds the slot until release is called.
//
// entry reads the member's current registry entry and the model the turn
// would run on, or says why the member may not act. It is called with no
// lock held, before the wait, during it and after it, so a member who is
// disabled, or whose limits change, while a turn waits is judged by the
// new entry.
func (s *Store) AdmitTurn(ctx context.Context, id string, entry func() (Member, Route, error), w TurnWait) (m Member, rt Route, release func(), err error) {
	if m, rt, err = entry(); err != nil {
		return m, rt, nil, err
	}
	// A turn that could not run now does not wait to be told so.
	if err = s.checkTurn(m, rt, false); err != nil {
		return m, rt, nil, err
	}
	release, waited, err := s.takeSlot(ctx, id, func() error { _, _, err := entry(); return err }, w)
	if err != nil {
		return m, rt, nil, err
	}
	if waited {
		m, rt, err = entry()
	}
	if err == nil {
		err = s.checkTurn(m, rt, true)
	}
	if err != nil {
		release()
		return m, rt, nil, err
	}
	return m, rt, release, nil
}

// checkTurn checks a member turn against a trustworthy ledger, the model,
// the daily and monthly budgets with TurnReserveUSD set aside for this
// turn, and the hourly turn rate; count adds it to the rate. A free model
// skips the budgets.
func (s *Store) checkTurn(m Member, rt Route, count bool) error {
	lim := m.Limits.Effective()
	if !lim.ModelAllowed(rt.Model) {
		return fmt.Errorf("%w (%s)", ErrModel, rt.Model)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	l, err := s.ledgerLocked(m.ID, now)
	if err != nil {
		return err
	}
	if !rt.Free && l.DayUSD+lim.TurnReserveUSD > lim.DailyUSD {
		return fmt.Errorf("%w ($%.2f of $%.2f)", ErrDailyBudget, l.DayUSD, lim.DailyUSD)
	}
	if !rt.Free && l.MonthUSD+lim.TurnReserveUSD > lim.MonthlyUSD {
		return fmt.Errorf("%w ($%.2f of $%.2f)", ErrMonthlyBudget, l.MonthUSD, lim.MonthlyUSD)
	}
	if !count {
		return turnRate(l, lim, now)
	}
	return s.countTurnLocked(m.ID, l, lim, now)
}

// turnRate refuses a turn over the hourly limit.
func turnRate(l *Ledger, lim Limits, now time.Time) error {
	if len(l.Turns) < lim.MaxTurnsPerHour {
		return nil
	}
	// The window slides: there is room again when enough turns are an hour old.
	free := time.Unix(l.Turns[len(l.Turns)-lim.MaxTurnsPerHour], 0).Add(time.Hour).Sub(now)
	minutes := max(int(math.Ceil(free.Minutes())), 1)
	unit := "minutes"
	if minutes == 1 {
		unit = "minute"
	}
	return fmt.Errorf("%w (%d); try again in %d %s", ErrTurnRate, lim.MaxTurnsPerHour, minutes, unit)
}

// countTurnLocked adds one turn to the hourly window and persists it.
func (s *Store) countTurnLocked(id string, l *Ledger, lim Limits, now time.Time) error {
	if err := turnRate(l, lim, now); err != nil {
		return err
	}
	l.Turns = append(l.Turns, now.Unix())
	return s.writeLedgerLocked(id, l)
}

// AdmitSteer counts a message folded into a member's running turn against
// the hourly turn rate (it starts no turn of its own).
func (s *Store) AdmitSteer(m Member) error {
	lim := m.Limits.Effective()
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	l, err := s.ledgerLocked(m.ID, now)
	if err != nil {
		return err
	}
	return s.countTurnLocked(m.ID, l, lim, now)
}

// OverBudget reports whether member m is at or over a cap once running,
// the cost so far of the turn in flight, is added to the recorded spend.
// The tool loop asks between rounds and ends the turn when it is. A ledger
// that cannot be read counts as over.
func (s *Store) OverBudget(m Member, running float64) bool {
	lim := m.Limits.Effective()
	s.mu.Lock()
	defer s.mu.Unlock()
	l, err := s.ledgerLocked(m.ID, s.now())
	if err != nil {
		return true
	}
	return l.DayUSD+running >= lim.DailyUSD || l.MonthUSD+running >= lim.MonthlyUSD
}

// AddCost records usd spent by member id's turn. The spend is never lost:
// when the ledger cannot be read or written it is kept in memory and the
// member's turns are refused until a write succeeds.
func (s *Store) AddCost(id string, usd float64) error {
	if usd <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	l, err := s.ledgerLocked(id, now)
	if err != nil {
		if l = s.usage.ledgers[id]; l == nil {
			l = &Ledger{}
			s.usage.ledgers[id] = l
		}
		l.roll(now)
		l.DayUSD += usd
		l.MonthUSD += usd
		s.usage.dirty[id] = true
		return err
	}
	l.DayUSD += usd
	l.MonthUSD += usd
	return s.writeLedgerLocked(id, l)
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
// search key and its quota are the owner's). Counts are persisted.
func (s *Store) AdmitTool(m Member, tool string) error {
	quota := toolQuota(m.Limits.Effective(), tool)
	if quota == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	l, err := s.ledgerLocked(m.ID, s.now())
	if err != nil {
		return err
	}
	if l.ToolUses[tool] >= quota {
		return fmt.Errorf("%w (%s: %d a day)", ErrToolQuota, tool, quota)
	}
	if l.ToolUses == nil {
		l.ToolUses = map[string]int{}
	}
	l.ToolUses[tool]++
	return s.writeLedgerLocked(m.ID, l)
}

// AdmitRelay counts one Relay request of member m against perHour,
// persisted in the ledger, and refuses it (counting nothing) once the
// limit is reached (phase 3).
func (s *Store) AdmitRelay(m Member, perHour int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, err := s.ledgerLocked(m.ID, s.now())
	if err != nil {
		return err
	}
	if len(l.Relays) >= perHour {
		return ErrRelayRate
	}
	l.Relays = append(l.Relays, s.now().Unix())
	return s.writeLedgerLocked(m.ID, l)
}

// AdmitEntityCommand counts one device command of member m against the
// member's hourly limit (Limits.EntityCommandsPerHour), persisted in the
// ledger, and refuses it (counting nothing) once the limit is reached or
// the ledger cannot be trusted (phase 4).
func (s *Store) AdmitEntityCommand(m Member) error {
	perHour := m.Limits.Effective().EntityCommandsPerHour
	s.mu.Lock()
	defer s.mu.Unlock()
	l, err := s.ledgerLocked(m.ID, s.now())
	if err != nil {
		return err
	}
	if len(l.EntityCmds) >= perHour {
		return fmt.Errorf("%w (%d an hour)", ErrEntityRate, perHour)
	}
	l.EntityCmds = append(l.EntityCmds, s.now().Unix())
	return s.writeLedgerLocked(m.ID, l)
}

// NoteAreaCovered records that an area grant of member id covers entity
// and reports whether that is new (never recorded before). The record is
// persisted, so a restart reports nothing again.
func (s *Store) NoteAreaCovered(id, entity string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, err := s.ledgerLocked(id, s.now())
	if err != nil {
		return false, err
	}
	for _, e := range l.AreaSeen {
		if e == entity {
			return false, nil
		}
	}
	l.AreaSeen = append(l.AreaSeen, entity)
	if len(l.AreaSeen) > maxAreaSeen {
		l.AreaSeen = append([]string(nil), l.AreaSeen[len(l.AreaSeen)-maxAreaSeen:]...)
	}
	return true, s.writeLedgerLocked(id, l)
}

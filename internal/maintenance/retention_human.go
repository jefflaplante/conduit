package maintenance

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"conduit/internal/config"
	"conduit/internal/database"
	"conduit/internal/housekeeping"
	"conduit/internal/sessions"
)

// session_retention_human (Phase C): human conversations outside threads
// are kept forever by default (owner decision). The owner may name key
// prefixes with an age (maintenance.retention.sessions, e.g.
// {"telegram_": 365}); then, with policy "on", this task deletes the
// OWNER's sessions under those prefixes whose last activity is older than
// the age. Its default policy is off and with no prefix configured it does
// nothing.
//
// Never touched, whatever the configuration:
//   - a session stamped with a member principal (members choose their own
//     thread retention; nothing of theirs is swept by an owner setting) or
//     with the system principal; an unstamped session is the owner's, the
//     owner tools' rule (sessions.MemberContextSQL);
//   - a session that belongs to a thread (threads.session_key; threads
//     have their own retention) or is any Main's home session
//     (threads.home_session_key);
//   - a topic session (key prefix topic_ or topics.session_key) and
//     automated sessions (session_cleanup's prefixes);
//   - a busy session (Busy, the gateway: a turn processing, queued or
//     admitted, a client that has it open, a pending approval);
//   - a session whose timestamps cannot be read.
//
// In the CLI there is no turn state, so the CLI deletes only while the
// gateway is not running (GatewayRunning); with a live gateway it records
// a dry run and the gateway's scheduler is the one that deletes.
//
// Deleting (retention_human_exec.go): first a backup (a verified
// scheduled archive young enough, else a VACUUM INTO of gateway.db), then
// transactions bounded by MESSAGE rows, oldest messages first, every
// session re-checked in each transaction; see execute.
//
// History, report and audit never name a session or a configured prefix
// (keys and prefixes can hold chat ids): prefixes appear as prefix#<n> in
// sorted order, deleted sessions as keyed references (AuditRef).
type HumanRetention struct {
	DB *sql.DB
	// Prefixes are normalized (config.NormalizeHumanRetention): prefix →
	// days. ConfigErr, when set, fails the task (the config validator
	// refuses such a file at load; this is belt and braces).
	Prefixes  map[string]int
	ConfigErr error
	// SearchPath is search.db ("" or missing: no mirror to prune);
	// OpenSearch opens it (an existing file only).
	SearchPath string
	OpenSearch func(path string) (*sql.DB, error)
	// Busy reports a session the gateway is using (gateway only).
	Busy func(key string) bool
	// GatewayRunning, when set (the CLI), reports a live gateway: then a
	// run deletes nothing and records a dry run.
	GatewayRunning func() bool
	// Backup makes sure a backup exists before the first deletion of a
	// run and says which (nil: refuse to delete).
	Backup func(ctx context.Context) (string, error)
	// AuditKey keys the audit references (called only when deleting).
	AuditKey func() []byte
	Now      func() time.Time
	// MessageBudget bounds the message rows one transaction deletes
	// (DefaultHumanMessageBudget); SessionsPerTx the sessions it finishes
	// (DefaultHumanSessionsPerTx); Yield is the pause between
	// transactions, so waiting writers get the lock (DefaultHumanYield).
	MessageBudget int
	SessionsPerTx int
	Yield         time.Duration
}

// Bounds of one deleting transaction.
const (
	DefaultHumanMessageBudget = 2000
	DefaultHumanSessionsPerTx = 100
	// DefaultHumanYield is longer than SQLite's busy handler sleeps
	// between its retries (at most 100 ms): a writer waiting on its busy
	// timeout wakes inside every pause and gets the lock, instead of
	// being starved by back-to-back transactions.
	DefaultHumanYield = 150 * time.Millisecond
)

// TaskHumanRetention is the task's name.
const TaskHumanRetention = config.HumanRetentionTask

func (h *HumanRetention) Spec() housekeeping.Spec {
	return housekeeping.Spec{
		Name: TaskHumanRetention,
		Description: "Delete the owner's human sessions (outside threads, topics and Main's home) under the prefixes in maintenance.retention.sessions, " +
			"inactive longer than their age; does nothing until prefixes are configured",
		Touches:     []string{"gateway.db sessions, messages, surfaces, dead letters of those sessions", "search.db message rows of those sessions"},
		Destructive: true, DryRun: true, Every: 7 * 24 * time.Hour, Policy: housekeeping.PolicyOff,
	}
}

func (h *HumanRetention) now() time.Time {
	if h.Now != nil {
		return h.Now().UTC()
	}
	return time.Now().UTC()
}

// humanCandidate is a session the plan selected, with what each
// transaction re-checks.
type humanCandidate struct {
	key       string
	updatedAt string
	messages  int
}

// humanPlan is what the selection found. byPrefix is indexed like
// sortedPrefixes.
type humanPlan struct {
	matched, messages, members int
	kept                       map[string]int // reason → sessions past their age but kept
	byPrefix                   []int
	oldest, oldestAny          time.Time
	candidates                 []humanCandidate
}

// sortedPrefixes are the configured prefixes in the order their indices
// (prefix#1, ...) refer to.
func (h *HumanRetention) sortedPrefixes() []string {
	out := make([]string, 0, len(h.Prefixes))
	for p := range h.Prefixes {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// longestPrefix returns the configured prefix key falls under, or "".
func (h *HumanRetention) longestPrefix(key string) string {
	best := ""
	for p := range h.Prefixes {
		if strings.HasPrefix(key, p) && len(p) > len(best) {
			best = p
		}
	}
	return best
}

// neverTouched reports why key may never be deleted by this task ("" =
// it may), for reasons that hold whatever the database says.
func neverTouched(key string) string {
	lk := strings.ToLower(key)
	if strings.HasPrefix(lk, sessions.TopicSessionKeyPrefix) {
		return "topic"
	}
	for _, auto := range config.DefaultPrunableSessionPrefixes {
		if strings.HasPrefix(lk, auto) {
			return "automated"
		}
	}
	return ""
}

// rangeEnd is the smallest string above every key starting with prefix
// (prefixes end in "_": the last byte is raised by one), for a range scan
// on the sessions primary key.
func rangeEnd(prefix string) string {
	b := []byte(prefix)
	b[len(b)-1]++
	return string(b)
}

// humanQueryer is a *sql.DB or a *sql.Tx.
type humanQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// protectedKeys returns the session keys held by threads (their own
// session and Main's home) and topics, by reason. Both tables are small
// (bounded thread and topic counts).
func protectedKeys(ctx context.Context, q humanQueryer) (map[string]string, error) {
	out := map[string]string{}
	add := func(table, query, reason string) error {
		var n int
		if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&n); err != nil || n == 0 {
			return err
		}
		rows, err := q.QueryContext(ctx, query)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				return err
			}
			if _, seen := out[k]; k != "" && !seen {
				out[k] = reason
			}
		}
		return rows.Err()
	}
	if err := add("threads", `SELECT session_key FROM threads`, "thread"); err != nil {
		return nil, err
	}
	if err := add("threads", `SELECT home_session_key FROM threads WHERE home_session_key != ''`, "home"); err != nil {
		return nil, err
	}
	if err := add("topics", `SELECT session_key FROM topics`, "topic"); err != nil {
		return nil, err
	}
	return out, nil
}

// principalCols selects whether the session is a member's (the owner
// tools' rule) and its stamped principal ("" = none).
var principalCols = sessions.MemberContextSQL("context") +
	`, CASE WHEN json_valid(context) THEN COALESCE(json_extract(context, '$.` + sessions.ContextPrincipal + `'), '') ELSE '' END`

// ownerOnly reports why a session's principal stamp excludes it ("" =
// the owner's).
func ownerOnly(isMember bool, stamp string) string {
	switch {
	case isMember:
		return "member"
	case stamp != "" && stamp != "owner":
		return "not_owner"
	}
	return ""
}

// humanScan is one session under a configured prefix.
type humanScan struct {
	key, prefix, updatedRaw string
	updatedOK               bool
	last                    time.Time
	excluded                string // ownerOnly's reason
}

// plan selects the sessions a run deletes. It only reads: a range scan of
// the sessions primary key per prefix, then per prefix one aggregate over
// idx_messages_session_ts (count and newest canonical timestamp per
// session), reading single timestamps only for sessions that hold
// non-canonical ones.
func (h *HumanRetention) plan(ctx context.Context) (*humanPlan, error) {
	now := h.now()
	prefixes := h.sortedPrefixes()
	hp := &humanPlan{kept: map[string]int{}, byPrefix: make([]int, len(prefixes))}
	if len(prefixes) == 0 {
		return hp, nil
	}
	prot, err := protectedKeys(ctx, h.DB)
	if err != nil {
		return nil, fmt.Errorf("read threads and topics: %w", err)
	}
	for pi, p := range prefixes {
		scans, err := h.scanSessions(ctx, p)
		if err != nil {
			return nil, err
		}
		if len(scans) == 0 {
			continue
		}
		stats, err := messageStats(ctx, h.DB, p)
		if err != nil {
			return nil, err
		}
		cutoff := now.AddDate(0, 0, -h.Prefixes[p])
		for _, s := range scans {
			hp.matched++
			if s.excluded == "member" {
				hp.members++
			}
			st := stats[s.key]
			last, badTS := s.last, false
			if st.newest.After(last) {
				last = st.newest
			}
			if st.nonCanonical > 0 {
				t, ok, err := newestNonCanonical(ctx, h.DB, s.key)
				if err != nil {
					return nil, err
				}
				if !ok {
					badTS = true
				} else if t.After(last) {
					last = t
				}
			}
			if s.updatedOK && !badTS && (hp.oldestAny.IsZero() || last.Before(hp.oldestAny)) {
				hp.oldestAny = last
			}
			reason := s.excluded
			if reason == "" {
				reason = neverTouched(s.key)
			}
			if reason == "" {
				reason = prot[s.key]
			}
			switch {
			case !s.updatedOK || badTS:
				hp.kept["unreadable"]++
			case !last.Before(cutoff):
			case reason != "":
				hp.kept[reason]++
			case h.Busy != nil && h.Busy(s.key):
				hp.kept["busy"]++
			default:
				hp.byPrefix[pi]++
				hp.messages += st.count
				if hp.oldest.IsZero() || last.Before(hp.oldest) {
					hp.oldest = last
				}
				hp.candidates = append(hp.candidates, humanCandidate{key: s.key, updatedAt: s.updatedRaw, messages: st.count})
			}
		}
	}
	return hp, nil
}

// scanSessions reads the sessions whose longest configured prefix is p.
func (h *HumanRetention) scanSessions(ctx context.Context, p string) ([]humanScan, error) {
	rows, err := h.DB.QueryContext(ctx, `SELECT key, CAST(updated_at AS TEXT), `+principalCols+`
		FROM sessions WHERE key >= ? AND key < ?`, p, rangeEnd(p))
	if err != nil {
		return nil, fmt.Errorf("scan sessions: %w", err)
	}
	defer rows.Close()
	var out []humanScan
	for rows.Next() {
		var s humanScan
		var upd sql.NullString
		var isMember bool
		var stamp string
		if err := rows.Scan(&s.key, &upd, &isMember, &stamp); err != nil {
			return nil, fmt.Errorf("scan sessions: %w", err)
		}
		if h.longestPrefix(s.key) != p {
			continue // a longer configured prefix owns it
		}
		s.prefix, s.updatedRaw, s.excluded = p, upd.String, ownerOnly(isMember, stamp)
		if upd.Valid {
			if t, ok := sessions.ParseStoredTime(upd.String); ok {
				s.updatedOK, s.last = true, t.UTC()
			}
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// msgStat is one session's messages: count, newest canonical timestamp,
// and how many timestamps are not canonical.
type msgStat struct {
	count, nonCanonical int
	newest              time.Time
}

// messageStats aggregates the messages of the sessions under prefix p on
// idx_messages_session_ts (session_key, timestamp).
func messageStats(ctx context.Context, q humanQueryer, p string) (map[string]msgStat, error) {
	canon := database.CanonicalTimeGlobSQL("timestamp")
	rows, err := q.QueryContext(ctx, `SELECT session_key, COUNT(*),
		CAST(MAX(CASE WHEN `+canon+` THEN timestamp END) AS TEXT),
		COALESCE(SUM(NOT COALESCE(`+canon+`, 0)), 0)
		FROM messages WHERE session_key >= ? AND session_key < ? GROUP BY session_key`, p, rangeEnd(p))
	if err != nil {
		return nil, fmt.Errorf("scan messages: %w", err)
	}
	defer rows.Close()
	out := map[string]msgStat{}
	for rows.Next() {
		var key string
		var st msgStat
		var newest sql.NullString
		if err := rows.Scan(&key, &st.count, &newest, &st.nonCanonical); err != nil {
			return nil, fmt.Errorf("scan messages: %w", err)
		}
		if newest.Valid {
			if t, ok := database.ParseStoredTime(newest.String); ok {
				st.newest = t.UTC()
			}
		}
		out[key] = st
	}
	return out, rows.Err()
}

// newestNonCanonical parses the session's non-canonical timestamps (legacy
// rows migration 10 could not rewrite) and returns the newest; ok is false
// when one does not parse.
func newestNonCanonical(ctx context.Context, q humanQueryer, key string) (time.Time, bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT CAST(timestamp AS TEXT) FROM messages
		WHERE session_key = ? AND NOT COALESCE(`+database.CanonicalTimeGlobSQL("timestamp")+`, 0)`, key)
	if err != nil {
		return time.Time{}, false, err
	}
	defer rows.Close()
	var newest time.Time
	for rows.Next() {
		var v sql.NullString
		if err := rows.Scan(&v); err != nil {
			return time.Time{}, false, err
		}
		t, ok := time.Time{}, false
		if v.Valid {
			t, ok = database.ParseStoredTime(v.String)
		}
		if !ok {
			return time.Time{}, false, rows.Err()
		}
		if t = t.UTC(); t.After(newest) {
			newest = t
		}
	}
	return newest, true, rows.Err()
}

// errHumanConfig is what history and report say for an invalid prefix
// map: the validator's own message names the prefix, which may hold a
// chat id.
var errHumanConfig = errors.New("maintenance.retention.sessions is invalid (see the config validation error at load)")

// Plan reports what a run would delete now.
func (h *HumanRetention) Plan(ctx context.Context) housekeeping.RetentionPlan {
	p := housekeeping.RetentionPlan{Task: TaskHumanRetention, Policy: housekeeping.PolicyOff, Configured: len(h.Prefixes) > 0}
	if h.ConfigErr != nil {
		p.Error = errHumanConfig.Error()
		return p
	}
	if !p.Configured {
		p.Detail = "keep forever: no prefix in maintenance.retention.sessions"
		return p
	}
	hp, err := h.plan(ctx)
	if err != nil {
		p.Error = err.Error()
		return p
	}
	p.Rows, p.Eligible, p.MemberSessions = hp.matched, len(hp.candidates), hp.members
	for _, n := range hp.kept {
		p.Kept += n
	}
	if p.Eligible > 0 {
		p.SetOldest(hp.oldest, h.now())
	} else {
		p.SetOldest(hp.oldestAny, h.now())
	}
	p.Detail = h.describe(hp)
	return p
}

// describe is a one-line plan: ages and eligible sessions per prefix (by
// index, never the prefix), messages, kept reasons.
func (h *HumanRetention) describe(hp *humanPlan) string {
	var parts []string
	for i, p := range h.sortedPrefixes() {
		parts = append(parts, fmt.Sprintf("prefix#%d %dd: %d", i+1, h.Prefixes[p], hp.byPrefix[i]))
	}
	s := strings.Join(parts, ", ") + fmt.Sprintf("; %d messages", hp.messages)
	if len(hp.kept) > 0 {
		reasons := make([]string, 0, len(hp.kept))
		for r, n := range hp.kept {
			reasons = append(reasons, fmt.Sprintf("%s %d", r, n))
		}
		sort.Strings(reasons)
		s += "; kept: " + strings.Join(reasons, ", ")
	}
	if hp.members > 0 {
		s += fmt.Sprintf("; member sessions skipped: %d", hp.members)
	}
	return s
}

// planDetails is the plan for the run history (counts only).
func (h *HumanRetention) planDetails(hp *humanPlan) map[string]any {
	type prefixCount struct {
		Index    int `json:"index"`
		Days     int `json:"days"`
		Eligible int `json:"eligible"`
	}
	var by []prefixCount
	for i, p := range h.sortedPrefixes() {
		by = append(by, prefixCount{Index: i + 1, Days: h.Prefixes[p], Eligible: hp.byPrefix[i]})
	}
	return map[string]any{"prefixes": len(h.Prefixes), "matched_sessions": hp.matched, "eligible_sessions": len(hp.candidates),
		"messages": hp.messages, "kept": hp.kept, "member_sessions_skipped": hp.members, "by_prefix": by}
}

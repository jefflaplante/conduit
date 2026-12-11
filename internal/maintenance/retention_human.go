package maintenance

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"conduit/internal/config"
	"conduit/internal/housekeeping"
	"conduit/internal/sessions"
)

// session_retention_human (Phase C): human conversations outside threads
// are kept forever by default (owner decision). The owner may name key
// prefixes with an age (maintenance.retention.sessions, e.g.
// {"telegram_": 365}); then, with policy "on", this task deletes sessions
// under those prefixes whose last activity is older than the age. Its
// default policy is off and with no prefix configured it does nothing.
//
// Never touched, whatever the configuration: a session that belongs to a
// thread (threads.session_key; threads have their own retention), any
// Main's home session (threads.home_session_key), a topic session (key
// prefix topic_ or topics.session_key), a session the gateway reports busy
// (Busy, in the gateway; the CLI has no turn state, so there the age
// itself, at least one day, and the re-check below stand in), a session
// whose timestamps cannot be read, and automated sessions
// (session_cleanup's).
//
// Deletion reuses session cleanup's path: batches of sessions, one
// IMMEDIATE transaction each, every session re-checked inside it (updated_at
// and message count unchanged since the plan, still not in a thread or a
// topic), then sessions.DeleteSessionWithSurfaceTx (messages and their
// gateway FTS rows, summaries, Claude Code mapping, saved surface, dead
// letters, the row); after the batches the sessions' rows in search.db's
// message mirror. The deletion audit records a keyed reference per session
// (AuditRef: session keys embed chat ids), never the key or any text.

// HumanRetention is the task.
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
	// Busy reports a session with a turn in progress (gateway only).
	Busy func(key string) bool
	// AuditKey keys the audit references (called only when deleting).
	AuditKey  func() []byte
	Now       func() time.Time
	BatchSize int
}

// TaskHumanRetention is the task's name.
const TaskHumanRetention = config.HumanRetentionTask

func (h *HumanRetention) Spec() housekeeping.Spec {
	return housekeeping.Spec{
		Name: TaskHumanRetention,
		Description: "Delete human sessions (outside threads, topics and Main's home) under the prefixes in maintenance.retention.sessions, " +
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

// humanCandidate is a session the plan selected, with what the batch
// re-checks.
type humanCandidate struct {
	key       string
	updatedAt string
	messages  int
}

// humanPlan is what the selection found.
type humanPlan struct {
	matched, messages int
	kept              map[string]int // reason → sessions past their age but kept
	byPrefix          map[string]int // prefix → eligible sessions
	oldest, oldestAny time.Time
	candidates        []humanCandidate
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

// protectedKeys returns the session keys held by threads (their own
// session and Main's home) and topics, by reason.
func protectedKeys(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (map[string]string, error) {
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
			if k != "" {
				if _, seen := out[k]; !seen {
					out[k] = reason
				}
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

// plan selects the sessions a run deletes. It only reads.
func (h *HumanRetention) plan(ctx context.Context) (*humanPlan, error) {
	now := h.now()
	hp := &humanPlan{kept: map[string]int{}, byPrefix: map[string]int{}}
	if len(h.Prefixes) == 0 {
		return hp, nil
	}
	prot, err := protectedKeys(ctx, h.DB)
	if err != nil {
		return nil, fmt.Errorf("read threads and topics: %w", err)
	}
	type scan struct {
		prefix     string
		updatedRaw string
		updatedOK  bool
		last       time.Time
		messages   int
		badTS      bool
	}
	scans := map[string]*scan{}
	var order []string
	rows, err := h.DB.QueryContext(ctx, `SELECT key, CAST(updated_at AS TEXT) FROM sessions`)
	if err != nil {
		return nil, fmt.Errorf("scan sessions: %w", err)
	}
	for rows.Next() {
		var key string
		var upd sql.NullString
		if err := rows.Scan(&key, &upd); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan sessions: %w", err)
		}
		p := h.longestPrefix(key)
		if p == "" {
			continue
		}
		s := &scan{prefix: p, updatedRaw: upd.String}
		if upd.Valid {
			if t, ok := sessions.ParseStoredTime(upd.String); ok {
				s.updatedOK, s.last = true, t.UTC()
			}
		}
		scans[key] = s
		order = append(order, key)
	}
	if err := closeRows(rows); err != nil {
		return nil, fmt.Errorf("scan sessions: %w", err)
	}
	if len(order) == 0 {
		return hp, nil
	}
	rows, err = h.DB.QueryContext(ctx, `SELECT session_key, CAST(timestamp AS TEXT) FROM messages`)
	if err != nil {
		return nil, fmt.Errorf("scan messages: %w", err)
	}
	for rows.Next() {
		var key string
		var ts sql.NullString
		if err := rows.Scan(&key, &ts); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan messages: %w", err)
		}
		s := scans[key]
		if s == nil {
			continue
		}
		s.messages++
		t, ok := time.Time{}, false
		if ts.Valid {
			t, ok = sessions.ParseStoredTime(ts.String)
		}
		if !ok {
			s.badTS = true
			continue
		}
		if t = t.UTC(); t.After(s.last) {
			s.last = t
		}
	}
	if err := closeRows(rows); err != nil {
		return nil, fmt.Errorf("scan messages: %w", err)
	}
	for _, key := range order {
		s := scans[key]
		hp.matched++
		if s.updatedOK && !s.badTS && (hp.oldestAny.IsZero() || s.last.Before(hp.oldestAny)) {
			hp.oldestAny = s.last
		}
		cutoff := now.AddDate(0, 0, -h.Prefixes[s.prefix])
		old := s.updatedOK && s.last.Before(cutoff)
		reason := neverTouched(key)
		if reason == "" {
			reason = prot[key]
		}
		switch {
		case !s.updatedOK || s.badTS:
			hp.kept["unreadable"]++
		case !old:
		case reason != "":
			hp.kept[reason]++
		case h.Busy != nil && h.Busy(key):
			hp.kept["busy"]++
		default:
			hp.byPrefix[s.prefix]++
			hp.messages += s.messages
			if hp.oldest.IsZero() || s.last.Before(hp.oldest) {
				hp.oldest = s.last
			}
			hp.candidates = append(hp.candidates, humanCandidate{key: key, updatedAt: s.updatedRaw, messages: s.messages})
		}
	}
	return hp, nil
}

// Plan reports what a run would delete now.
func (h *HumanRetention) Plan(ctx context.Context) housekeeping.RetentionPlan {
	p := housekeeping.RetentionPlan{Task: TaskHumanRetention, Policy: housekeeping.PolicyOff, Configured: len(h.Prefixes) > 0}
	if h.ConfigErr != nil {
		p.Error = h.ConfigErr.Error()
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
	p.Rows, p.Eligible = hp.matched, len(hp.candidates)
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

// describe is a one-line plan: ages per prefix, messages, kept reasons.
// Prefixes are config values, not data.
func (h *HumanRetention) describe(hp *humanPlan) string {
	var parts []string
	keys := make([]string, 0, len(h.Prefixes))
	for p := range h.Prefixes {
		keys = append(keys, p)
	}
	sort.Strings(keys)
	for _, p := range keys {
		parts = append(parts, fmt.Sprintf("%s %dd: %d", p, h.Prefixes[p], hp.byPrefix[p]))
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
	return s
}

func (h *HumanRetention) Run(ctx context.Context, dryRun bool) housekeeping.Result {
	if h.ConfigErr != nil {
		return failed(h.ConfigErr)
	}
	if len(h.Prefixes) == 0 {
		return housekeeping.Result{OK: true, Summary: "nothing to do: no prefix in maintenance.retention.sessions (human sessions are kept forever)"}
	}
	hp, err := h.plan(ctx)
	if err != nil {
		return failed(err)
	}
	details := map[string]any{"matched_sessions": hp.matched, "eligible_sessions": len(hp.candidates), "messages": hp.messages,
		"kept": hp.kept, "by_prefix": hp.byPrefix}
	if dryRun || len(hp.candidates) == 0 {
		verb := "would delete"
		if !dryRun {
			verb = "deleted"
		}
		return housekeeping.Result{OK: true, Details: details,
			Summary: fmt.Sprintf("%s %d of %d human sessions (%s)", verb, len(hp.candidates), hp.matched, h.describe(hp))}
	}
	deleted, msgKeys, skipped, batches, err := h.execute(ctx, hp.candidates)
	details["batches"], details["skipped_changed"] = batches, skipped
	res := housekeeping.Result{OK: err == nil, Details: details, Removed: len(deleted),
		Summary: fmt.Sprintf("deleted %d of %d human sessions in %d batch(es) (%d skipped: changed since planning)", len(deleted), hp.matched, batches, skipped)}
	if len(deleted) > 0 {
		var key []byte
		if h.AuditKey != nil {
			key = h.AuditKey()
		}
		ids := make([]string, len(deleted))
		for i, k := range deleted {
			ids[i] = AuditRef(key, "session", k)
		}
		res.Deleted = []housekeeping.Deletion{{Kind: "session", IDs: ids}}
	}
	if err != nil {
		res.Err = err
		res.Summary += "; stopped: " + err.Error()
	}
	if n, werr := h.pruneSearch(ctx, msgKeys); werr != nil {
		// Not fatal: the gateway rebuilds the mirror when its row count
		// differs, and the thread pruner sweeps orphans.
		res.Warnings = append(res.Warnings, "search.db: "+werr.Error())
	} else {
		details["search_rows_deleted"] = n
	}
	return res
}

// execute deletes the candidates in batches. It returns the deleted keys,
// those of them that had messages, how many were skipped and the batches.
func (h *HumanRetention) execute(ctx context.Context, cands []humanCandidate) (deleted, withMessages []string, skipped, batches int, err error) {
	batch := h.BatchSize
	if batch <= 0 {
		batch = DefaultPruneBatchSize
	}
	tables, err := sessions.DetectDependentTables(ctx, h.DB)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	for i := 0; i < len(cands); i += batch {
		if err := ctx.Err(); err != nil {
			return deleted, withMessages, skipped, batches, err
		}
		part := cands[i:min(i+batch, len(cands))]
		var got, gotMsg []string
		var sk int
		err := housekeeping.RetryBusy(ctx, func() error {
			var err error
			got, gotMsg, sk, err = h.deleteBatch(ctx, part, tables)
			return err
		})
		if err != nil {
			return deleted, withMessages, skipped, batches, fmt.Errorf("batch %d: %w", batches+1, err)
		}
		batches++
		deleted = append(deleted, got...)
		withMessages = append(withMessages, gotMsg...)
		skipped += sk
	}
	return deleted, withMessages, skipped, batches, nil
}

// deleteBatch deletes one batch in one transaction, re-checking every
// session first.
func (h *HumanRetention) deleteBatch(ctx context.Context, part []humanCandidate, tables sessions.DependentTables) (deleted, withMessages []string, skipped int, err error) {
	tx, err := h.DB.BeginTx(ctx, nil) // _txlock=immediate: the write lock up front
	if err != nil {
		return nil, nil, 0, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	prot, err := protectedKeys(ctx, tx)
	if err != nil {
		return nil, nil, 0, err
	}
	for _, c := range part {
		if h.longestPrefix(c.key) == "" || neverTouched(c.key) != "" {
			return nil, nil, 0, fmt.Errorf("refusing to delete a session outside the configured human prefixes")
		}
		var upd sql.NullString
		var n int
		err := tx.QueryRowContext(ctx, `SELECT CAST(updated_at AS TEXT),
			(SELECT COUNT(*) FROM messages WHERE session_key = s.key) FROM sessions s WHERE key = ?`, c.key).Scan(&upd, &n)
		if errors.Is(err, sql.ErrNoRows) {
			skipped++
			continue
		}
		if err != nil {
			return nil, nil, 0, err
		}
		if upd.String != c.updatedAt || n != c.messages || prot[c.key] != "" || (h.Busy != nil && h.Busy(c.key)) {
			skipped++
			continue
		}
		if err := sessions.DeleteSessionWithSurfaceTx(ctx, tx, c.key, tables); err != nil {
			return nil, nil, 0, err
		}
		deleted = append(deleted, c.key)
		if c.messages > 0 {
			withMessages = append(withMessages, c.key)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, 0, err
	}
	return deleted, withMessages, skipped, nil
}

// pruneSearch removes the deleted sessions' rows from search.db's message
// mirror, when that file exists.
func (h *HumanRetention) pruneSearch(ctx context.Context, keys []string) (int, error) {
	if len(keys) == 0 || h.SearchPath == "" || h.OpenSearch == nil {
		return 0, nil
	}
	if _, err := os.Stat(h.SearchPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	sdb, err := h.OpenSearch(h.SearchPath)
	if err != nil {
		return 0, err
	}
	defer sdb.Close()
	return PruneSearchIndex(ctx, sdb, keys, h.BatchSize)
}

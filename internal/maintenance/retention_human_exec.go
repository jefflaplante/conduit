package maintenance

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"conduit/internal/database"
	"conduit/internal/housekeeping"
	"conduit/internal/sessions"
)

// Deleting human sessions without holding the write lock long.
//
// Every transaction deletes at most MessageBudget message rows (each with
// its FTS trigger work) and finishes at most SessionsPerTx sessions. A
// session with more messages than the budget is trimmed over several
// transactions, oldest messages first; its session row, saved surface,
// dead letters and summaries go in the transaction that deletes its last
// message. Every transaction first re-checks each session it touches:
// the row is still there with the updated_at the plan saw, its message
// count is what the plan saw minus what this run deleted (so no message
// arrived), it is still not a thread's, a Main home or a topic, not a
// member's, and not busy. A session that fails the re-check is left alone
// from then on; if earlier transactions already deleted some of its
// messages it stays partially trimmed. That happens only when it became
// active during the run, and its remaining messages are the newest ones.
// Between transactions the task pauses (Yield) so waiting writers get
// the lock.

// humanProgress is one candidate's state across transactions.
type humanProgress struct {
	deleted int      // messages deleted so far
	msgIDs  []string // their ids (search.db rows of a session left partial)
	done    bool     // session row deleted
	stopped bool     // re-check failed: left alone
}

// humanTxResult is what one transaction did, applied only after commit.
type humanTxResult struct {
	next     int
	msgIDs   map[int][]string
	finished []int
	stopped  []int
}

func (h *HumanRetention) budgets() (msgs, sessionsPerTx int, yield time.Duration) {
	msgs, sessionsPerTx, yield = h.MessageBudget, h.SessionsPerTx, h.Yield
	if msgs <= 0 {
		msgs = DefaultHumanMessageBudget
	}
	if sessionsPerTx <= 0 {
		sessionsPerTx = DefaultHumanSessionsPerTx
	}
	if yield <= 0 {
		yield = DefaultHumanYield
	}
	return msgs, sessionsPerTx, yield
}

// humanOutcome is what execute did.
type humanOutcome struct {
	deleted      []string // session keys deleted
	withMessages []string // of those, the ones that had messages
	partialIDs   []string // message ids deleted from sessions left partial
	partial      int      // sessions left partially trimmed
	skipped      int      // sessions left alone by the re-check
	messages     int      // message rows deleted
	txs          int
}

// execute deletes the candidates in message-budgeted transactions.
func (h *HumanRetention) execute(ctx context.Context, cands []humanCandidate) (humanOutcome, error) {
	var out humanOutcome
	budget, perTx, yield := h.budgets()
	tables, err := sessions.DetectDependentTables(ctx, h.DB)
	if err != nil {
		return out, err
	}
	prog := make([]humanProgress, len(cands))
	i := 0
	for i < len(cands) {
		if err := ctx.Err(); err != nil {
			h.collect(cands, prog, &out)
			return out, err
		}
		var res humanTxResult
		err := housekeeping.RetryBusy(ctx, func() error {
			var err error
			res, err = h.humanTx(ctx, cands, prog, i, budget, perTx, tables)
			return err
		})
		if err != nil {
			h.collect(cands, prog, &out)
			return out, fmt.Errorf("transaction %d: %w", out.txs+1, err)
		}
		out.txs++
		for idx, ids := range res.msgIDs {
			prog[idx].deleted += len(ids)
			prog[idx].msgIDs = append(prog[idx].msgIDs, ids...)
			out.messages += len(ids)
		}
		for _, idx := range res.finished {
			prog[idx].done = true
		}
		for _, idx := range res.stopped {
			prog[idx].stopped = true
		}
		i = res.next
		if i < len(cands) {
			t := time.NewTimer(yield)
			select {
			case <-ctx.Done():
				t.Stop()
			case <-t.C:
			}
		}
	}
	h.collect(cands, prog, &out)
	return out, nil
}

// collect turns the per-candidate progress into the outcome.
func (h *HumanRetention) collect(cands []humanCandidate, prog []humanProgress, out *humanOutcome) {
	for i, p := range prog {
		switch {
		case p.done:
			out.deleted = append(out.deleted, cands[i].key)
			if cands[i].messages > 0 {
				out.withMessages = append(out.withMessages, cands[i].key)
			}
		case p.deleted > 0:
			out.partial++
			out.partialIDs = append(out.partialIDs, p.msgIDs...)
		}
		if p.stopped {
			out.skipped++
		}
	}
}

// humanTx is one transaction starting at candidate start. It changes
// nothing in prog: the caller applies the result after the commit, so a
// retried or failed transaction leaves no trace.
func (h *HumanRetention) humanTx(ctx context.Context, cands []humanCandidate, prog []humanProgress, start, budget, perTx int, tables sessions.DependentTables) (humanTxResult, error) {
	res := humanTxResult{next: start, msgIDs: map[int][]string{}}
	tx, err := h.DB.BeginTx(ctx, nil) // _txlock=immediate: the write lock up front
	if err != nil {
		return res, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	prot, err := protectedKeys(ctx, tx)
	if err != nil {
		return res, err
	}
	used, finished := 0, 0
	i := start
	for i < len(cands) && used < budget && finished < perTx {
		c, p := cands[i], prog[i]
		if h.longestPrefix(c.key) == "" || neverTouched(c.key) != "" {
			return res, errors.New("refusing to delete a session outside the configured human prefixes")
		}
		ok, err := h.recheck(ctx, tx, c, c.messages-p.deleted, prot)
		if err != nil {
			return res, err
		}
		if !ok {
			res.stopped = append(res.stopped, i)
			i++
			continue
		}
		left := c.messages - p.deleted
		if n := min(budget-used, left); n > 0 {
			ids, err := deleteOldestMessages(ctx, tx, c.key, n)
			if err != nil {
				return res, err
			}
			res.msgIDs[i] = ids
			used += len(ids)
			left -= len(ids)
		}
		if left > 0 {
			break // budget spent: the rest of this session next time
		}
		if err := sessions.DeleteSessionWithSurfaceTx(ctx, tx, c.key, tables); err != nil {
			return res, err
		}
		res.finished = append(res.finished, i)
		finished++
		i++
	}
	if err := tx.Commit(); err != nil {
		return res, err
	}
	res.next = i
	return res, nil
}

// recheck reports whether c may still be deleted, inside tx: unchanged
// since the plan (updated_at, and the message count the plan saw minus
// what this run deleted), not a thread's, a Main home or a topic, the
// owner's, not busy.
func (h *HumanRetention) recheck(ctx context.Context, tx *sql.Tx, c humanCandidate, wantMessages int, prot map[string]string) (bool, error) {
	var upd sql.NullString
	var n int
	var isMember bool
	var stamp string
	err := tx.QueryRowContext(ctx, `SELECT CAST(updated_at AS TEXT),
		(SELECT COUNT(*) FROM messages WHERE session_key = s.key), `+principalCols+`
		FROM sessions s WHERE key = ?`, c.key).Scan(&upd, &n, &isMember, &stamp)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return upd.String == c.updatedAt && n == wantMessages && prot[c.key] == "" && ownerOnly(isMember, stamp) == "" &&
		(h.Busy == nil || !h.Busy(c.key)), nil
}

// deleteOldestMessages deletes up to n of the session's messages, oldest
// first (timestamp, then insertion order, on idx_messages_session_ts),
// and returns their ids.
func deleteOldestMessages(ctx context.Context, tx *sql.Tx, key string, n int) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `DELETE FROM messages WHERE rowid IN (
		SELECT rowid FROM messages WHERE session_key = ? ORDER BY timestamp, rowid LIMIT ?) RETURNING id`, key, n)
	if err != nil {
		return nil, fmt.Errorf("delete messages: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (h *HumanRetention) Run(ctx context.Context, dryRun bool) housekeeping.Result {
	if h.ConfigErr != nil {
		return failed(errHumanConfig)
	}
	if len(h.Prefixes) == 0 {
		return housekeeping.Result{OK: true, Summary: "nothing to do: no prefix in maintenance.retention.sessions (human sessions are kept forever)"}
	}
	hp, err := h.plan(ctx)
	if err != nil {
		return failed(err)
	}
	details := h.planDetails(hp)
	if !dryRun && h.GatewayRunning != nil && h.GatewayRunning() {
		return housekeeping.Result{OK: true, RanDry: true, Details: details,
			Summary: fmt.Sprintf("not run (gateway running; the gateway's scheduler runs this task): would delete %d of %d human sessions (%s)",
				len(hp.candidates), hp.matched, h.describe(hp))}
	}
	if dryRun || len(hp.candidates) == 0 {
		verb := "would delete"
		if !dryRun {
			verb = "deleted"
		}
		return housekeeping.Result{OK: true, Details: details,
			Summary: fmt.Sprintf("%s %d of %d human sessions (%s)", verb, len(hp.candidates), hp.matched, h.describe(hp))}
	}
	// A backup first: a verified archive young enough, else VACUUM INTO.
	if h.Backup == nil {
		return failed(errors.New("refusing to delete human sessions: no backup available (configure maintenance.backups or run from the CLI)"))
	}
	backup, err := h.Backup(ctx)
	if err != nil {
		return failed(fmt.Errorf("refusing to delete human sessions without a backup: %w", err))
	}
	details["backup"] = backup
	out, err := h.execute(ctx, hp.candidates)
	details["transactions"], details["messages_deleted"] = out.txs, out.messages
	details["skipped_changed"], details["partially_trimmed"] = out.skipped, out.partial
	res := housekeeping.Result{OK: err == nil, Details: details, Removed: len(out.deleted),
		Summary: fmt.Sprintf("deleted %d of %d human sessions (%d messages) in %d transaction(s); %d skipped (changed or busy since planning), %d partially trimmed; backup: %s",
			len(out.deleted), hp.matched, out.messages, out.txs, out.skipped, out.partial, backup)}
	if len(out.deleted) > 0 {
		var key []byte
		if h.AuditKey != nil {
			key = h.AuditKey()
		}
		ids := make([]string, len(out.deleted))
		for i, k := range out.deleted {
			ids[i] = AuditRef(key, "session", k)
		}
		res.Deleted = append(res.Deleted, housekeeping.Deletion{Kind: "session", IDs: ids})
	}
	if len(out.partialIDs) > 0 {
		res.Deleted = append(res.Deleted, housekeeping.Deletion{Kind: "message", IDs: out.partialIDs})
	}
	if err != nil {
		res.Err = err
		res.Summary += "; stopped: " + err.Error()
	}
	if n, werr := h.pruneSearch(ctx, out.withMessages, out.partialIDs); werr != nil {
		// Not fatal: the gateway rebuilds the mirror when its row count
		// differs, and the thread pruner sweeps orphans.
		res.Warnings = append(res.Warnings, "search.db: "+werr.Error())
	} else {
		details["search_rows_deleted"] = n
	}
	return res
}

// pruneSearch removes search.db mirror rows: by session for the sessions
// deleted whole, by message id for the messages of sessions left partial.
func (h *HumanRetention) pruneSearch(ctx context.Context, keys, msgIDs []string) (int, error) {
	if (len(keys) == 0 && len(msgIDs) == 0) || h.SearchPath == "" || h.OpenSearch == nil {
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
	n, err := PruneSearchIndex(ctx, sdb, keys, DefaultPruneBatchSize)
	if err != nil || len(msgIDs) == 0 {
		return n, err
	}
	ok, err := tableExists(ctx, sdb, "messages_fts")
	if err != nil || !ok {
		return n, err
	}
	for start := 0; start < len(msgIDs); start += DefaultPruneBatchSize {
		part := msgIDs[start:min(start+DefaultPruneBatchSize, len(msgIDs))]
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}
		q := `DELETE FROM messages_fts WHERE message_id IN (?` + strings.Repeat(",?", len(part)-1) + `)`
		if err := database.RetryOnBusy(5, func() error {
			r, err := sdb.ExecContext(ctx, q, args...)
			if err == nil {
				n += rowsAffected(r)
			}
			return err
		}); err != nil {
			return n, err
		}
	}
	return n, nil
}

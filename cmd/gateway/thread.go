package main

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"text/tabwriter"
	"time"

	"conduit/internal/config"
	"conduit/internal/datadir"
	"conduit/internal/principal"
	"conduit/internal/searchdb"
	"conduit/internal/sessions"
	"conduit/internal/threads"

	"github.com/spf13/cobra"
)

// ThreadRootCmd is `conduit thread`: the owner's view of the synced thread
// lists (docs/rich-client.md, "Threads") and early deletion, which no
// client can do.
func ThreadRootCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "thread",
		Short: "List or delete synced conversation threads",
		Long: `Synced threads are the conversations rich clients (the app) show in their
thread list. 'list' shows them with their retention state; 'delete' removes
one archived thread with its session, messages, search rows and session
surface now, without waiting for retention; 'memo' lists, shows and deletes
the memos retention writes before it deletes a thread. Titles are shown only by
'list'; nothing here is logged with a title.`,
	}
	cmd.AddCommand(threadListCmd(), threadDeleteCmd(), threadMemoCmd(), threadRetentionCmd())
	return cmd
}

func threadListCmd() *cobra.Command {
	var who string
	var asJSON, titles bool
	c := &cobra.Command{
		Use:   "list",
		Short: "List the owner's threads (members: counts only, or --principal m_<name> --titles)",
		Long: `List synced threads. By default the owner's threads are listed and each
household member's threads are only counted: a member's titles are their
private data. --principal m_<name> --titles prints that member's titles.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			env, err := loadMaintenanceEnv()
			if err != nil {
				return err
			}
			db, err := initDatabase(env.dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			return threadList(cmd.Context(), cmd.OutOrStdout(), db, threadPolicy(env.cfg), who, titles, asJSON, time.Now())
		},
	}
	c.Flags().StringVar(&who, "principal", principal.OwnerID, "Whose threads (owner or m_<name>)")
	c.Flags().BoolVar(&titles, "titles", false, "With --principal m_<name>: print that member's titles")
	c.Flags().BoolVar(&asJSON, "json", false, "JSON output")
	return c
}

// threadPolicy is the configured retention.
func threadPolicy(cfg *config.Config) threads.RetentionPolicy {
	if cfg == nil {
		return threads.RetentionPolicy{DefaultDays: threads.DefaultRetentionDays}
	}
	return threads.RetentionPolicy{
		DefaultDays:   cfg.Threads.EffectiveArchiveRetentionDays(),
		MemberMaxDays: cfg.Threads.MemberMaxRetentionDays,
		SummaryReview: time.Duration(cfg.Threads.EffectiveSummaryReviewDays()) * 24 * time.Hour,
	}
}

func threadDays(ctx context.Context, store *threads.Store, policy threads.RetentionPolicy, principalID string) int {
	chosen, err := store.RetentionChoice(ctx, principalID)
	if err != nil {
		chosen = nil
	}
	return threadDaysFor(policy, principalID, chosen)
}

// threadDaysFor is the retention that applies to principalID.
func threadDaysFor(policy threads.RetentionPolicy, principalID string, chosen *int) int {
	p, _ := principal.Parse(principalID)
	return policy.Effective(p.IsMember(), chosen)
}

type threadRow struct {
	Principal      string `json:"principal"`
	ID             string `json:"id"`
	Title          string `json:"title"`
	State          string `json:"state"`
	Messages       int    `json:"messages"`
	ArchivedAt     string `json:"archived_at,omitempty"`
	ExpiresAt      string `json:"expires_at,omitempty"`
	RetentionState string `json:"retention_state,omitempty"`
	MemoState      string `json:"memo_state,omitempty"`
	MemoReason     string `json:"memo_reason,omitempty"`
	MemoCoverage   string `json:"memo_coverage,omitempty"`
	DeleteAfter    string `json:"delete_after,omitempty"`
}

func threadList(ctx context.Context, out io.Writer, db *sql.DB, policy threads.RetentionPolicy, who string, titles, asJSON bool, now time.Time) error {
	if ctx == nil {
		ctx = context.Background()
	}
	p, err := principal.Parse(who)
	if err != nil || p.Kind == principal.KindSystem {
		return fmt.Errorf("--principal must be owner or m_<name> (got %q)", who)
	}
	if p.IsMember() && !titles {
		return fmt.Errorf("a member's thread titles are their private data; add --titles to print %s's", p.ID)
	}
	store := threads.NewStore(db)
	list, err := store.All(ctx, p.ID)
	if err != nil {
		return err
	}
	counts := map[string]int{}
	if p.IsOwner() {
		all, err := store.All(ctx, "")
		if err != nil {
			return err
		}
		for _, t := range all {
			if t.Principal != principal.OwnerID {
				counts[t.Principal]++
			}
		}
	}
	days := map[string]int{}
	rows := make([]threadRow, 0, len(list))
	// The deletion mode the gateway last applied, and its trusted time.
	st, err := store.RetentionStatus(ctx)
	if err != nil {
		return err
	}
	mode := st.Mode
	if mode == "" {
		mode = threads.DeletionOff
	}
	if !st.Trusted.IsZero() {
		now = st.Trusted
	}
	review := cmp.Or(policy.SummaryReview, threads.DefaultSummaryReview)
	for _, t := range list {
		d, ok := days[t.Principal]
		if !ok {
			d = threadDays(ctx, store, policy, t.Principal)
			days[t.Principal] = d
		}
		r := threadRow{Principal: t.Principal, ID: t.ID, Title: t.Title, State: "open", Messages: t.MessageCount}
		if t.Main {
			r.State = "main"
		}
		if t.Archived() {
			r.State = "archived"
			r.ArchivedAt = t.ArchivedAt.UTC().Format(time.RFC3339)
			exp, st := threads.Expiry(t, d, now)
			if !exp.IsZero() {
				r.ExpiresAt = exp.UTC().Format(time.RFC3339)
			}
			r.RetentionState = st
			var memo *threads.Memo
			if m, err := store.MemoFor(ctx, t.Principal, t.SessionKey); err == nil {
				memo = &m
				r.MemoState, r.MemoCoverage = m.State, m.Coverage
				if m.State == threads.MemoWaiting || m.State == threads.MemoInProgress {
					r.MemoReason = m.Reason
				}
			}
			if da := store.DeleteAfter(ctx, t, d, now, mode, review, memo); !da.IsZero() {
				r.DeleteAfter = da.UTC().Format(time.RFC3339)
			}
		} else if t.Keep {
			r.RetentionState = threads.StateKept
		}
		if t.SessionGone {
			r.State += " (session gone)"
		}
		rows = append(rows, r)
	}
	if asJSON {
		return json.NewEncoder(out).Encode(map[string]interface{}{"principal": p.ID, "threads": rows, "member_thread_counts": counts})
	}
	if p.IsMember() {
		fmt.Fprintf(out, "Threads of %s: the member's private data.\n", p.ID)
	}
	if len(rows) == 0 {
		fmt.Fprintln(out, "No threads.")
	}
	defer func() {
		for _, id := range sortedKeys(counts) {
			fmt.Fprintf(out, "%s: %d thread(s) (titles: --principal %s --titles)\n", id, counts[id], id)
		}
	}()
	if len(rows) == 0 {
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "PRINCIPAL\tID\tSTATE\tMESSAGES\tARCHIVED\tEXPIRES\tNOT BEFORE\tRETENTION\tMEMO\tTITLE")
	for _, r := range rows {
		memo := r.MemoState
		if r.MemoCoverage != "" && r.MemoState != "" {
			memo += " " + r.MemoCoverage
		}
		if r.MemoReason != "" {
			memo += " (" + r.MemoReason + ")"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Principal, r.ID, r.State, r.Messages,
			dash(r.ArchivedAt), dash(r.ExpiresAt), dash(r.DeleteAfter), dash(threadStateText(r.RetentionState)), dash(memo), r.Title)
	}
	return w.Flush()
}

func sortedKeys(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func threadStateText(s string) string {
	switch s {
	case threads.StateWaiting:
		return "due (deleted after its memo)"
	case threads.StateAutoArchived:
		return "kept (archived automatically)"
	}
	return s
}

func threadDeleteCmd() *cobra.Command {
	var who string
	var yes, offline bool
	c := &cobra.Command{
		Use:   "delete <thread id>",
		Short: "Delete one archived thread with its session and messages now",
		Long: `Delete one archived thread now: its row, its session, the session's messages
(and their gateway.db search rows), the session surface and dead letters, its
memo (text, evidence notes, media ids) and its due record go in one
transaction, which also queues the purge of its search.db rows, the removal
of the memo's Brain copy and the audit line; this command then does them
(anything that fails stays queued for the gateway's next run). Open threads are refused: archive
the thread in the app first, which also stops any work running in it. Main is
never deleted, nor a thread active in the last 10 minutes.

The gateway keeps running turns and pending approvals in memory, so this
command refuses to run while the gateway is running (its pidfile names a live
process): stop it first, or pass --offline if you know it is not running.
The deletion is recorded by id in <data_dir>/logs/threads.jsonl. Clients
learn of it at their next sync.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if why := agentShellReason(); why != "" {
				return fmt.Errorf("refused (%s): deleting threads is the owner's step, never the agent's", why)
			}
			if !yes {
				return errors.New("this deletes the thread's messages for good; pass --yes to confirm")
			}
			if !offline && gatewayRunning() {
				return errors.New("the gateway is running: a turn or an approval may be in progress in this thread; stop the gateway first (or pass --offline if it is not running)")
			}
			env, err := loadMaintenanceEnv()
			if err != nil {
				return err
			}
			db, err := initDatabase(env.dbPath)
			if err != nil {
				return err
			}
			defer db.Close()
			var searchDB *sql.DB
			if sdb := openSearchIndex(env); sdb != nil {
				searchDB = sdb
				defer sdb.Close()
			}
			res, err := threadDelete(cmd.Context(), db, who, args[0], time.Now(), cliOutbox(env, searchDB, cmd.ErrOrStderr()))
			if err != nil {
				return err
			}
			memo := "no memo"
			if res.Memos > 0 {
				memo = "its memo removed too"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Deleted thread %s (%s): session and messages removed, %s; search index rows: %d.\n",
				res.ID, res.Principal, memo, res.Indexed)
			if res.Left > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "%d queued step(s) could not be done now and stay queued for the gateway's next retention run.\n", res.Left)
			}
			return nil
		},
	}
	c.Flags().StringVar(&who, "principal", principal.OwnerID, "The thread's principal (owner or m_<name>)")
	c.Flags().BoolVar(&yes, "yes", false, "Confirm the deletion")
	c.Flags().BoolVar(&offline, "offline", false, "The gateway is not running (skip the pidfile check)")
	return c
}

// threadDeletion is what threadDelete removed.
type threadDeletion struct {
	ID, Principal, SessionKey string
	Memos                     int // memo rows removed with the thread
	Indexed                   int // search.db rows purged now
	Left                      int // queued steps not done now
}

// threadRecentActivity is how recently active a thread may not be deleted.
const threadRecentActivity = 10 * time.Minute

// gatewayRunning reports whether the gateway's pidfile names a live
// process (tests replace it).
var gatewayRunning = func() bool {
	pid, _, err := readGatewayPidfile()
	return err == nil && pid > 0 && processAlive(pid)
}

// threadDelete deletes one archived thread, its session and its memo in
// one gateway.db transaction (threads.Store.Delete with the same session
// deletion member purge uses), which queues the search purge, the Brain
// removal and the audit line; then it drains that queue with h.
func threadDelete(ctx context.Context, db *sql.DB, who, id string, now time.Time, h threads.OutboxHandlers) (threadDeletion, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var res threadDeletion
	if _, err := principal.Parse(who); err != nil {
		return res, err
	}
	store := threads.NewStore(db)
	t, err := store.Get(ctx, who, id)
	if err != nil {
		return res, fmt.Errorf("thread %s of %s: %w", id, who, err)
	}
	if !t.Archived() {
		return res, fmt.Errorf("thread %s is open; archive it in the app first", id)
	}
	if !t.LastActivityAt.IsZero() && now.Sub(t.LastActivityAt) < threadRecentActivity {
		return res, fmt.Errorf("thread %s was active in the last %v; try again later", id, threadRecentActivity)
	}
	tables, err := sessions.DetectDependentTables(ctx, db)
	if err != nil {
		return res, err
	}
	gone, _, memos, err := store.Delete(ctx, who, id, func(ctx context.Context, tx *sql.Tx, key string) error {
		return sessions.DeleteSessionWithSurfaceTx(ctx, tx, key, tables)
	}, map[string]any{"event": "thread_deleted", "by": "cli"})
	if err != nil {
		return res, err
	}
	res = threadDeletion{ID: gone.ID, Principal: gone.Principal, SessionKey: gone.SessionKey, Memos: memos}
	purge := h.Purge
	h.Purge = func(ctx context.Context, key string) error {
		if purge == nil {
			return nil
		}
		err := purge(ctx, key)
		if err == nil && key == gone.SessionKey {
			res.Indexed++
		}
		return err
	}
	dr, err := store.DrainOutbox(ctx, h)
	res.Left = dr.Failed + dr.Left
	return res, err
}

// cliOutbox does the outbox work a CLI command can do: search purges (a
// configured index that cannot be opened fails, so the row stays), Brain
// removals in the principal's own brain.db, and audit lines. Brain copies
// are left for the gateway.
func cliOutbox(env *maintenanceEnv, searchDB *sql.DB, warn io.Writer) threads.OutboxHandlers {
	return threads.OutboxHandlers{
		Purge: func(ctx context.Context, key string) error {
			if searchDB == nil {
				if searchExpected(env) {
					return errors.New("the search index exists but could not be opened")
				}
				return nil
			}
			_, err := searchdb.PurgeSessionMessages(ctx, searchDB, []string{key})
			return err
		},
		BrainDelete: func(_ context.Context, principalID, key string) error {
			p, err := principal.Parse(principalID)
			if err != nil {
				return nil
			}
			if err := deleteMemoBrainCLI(env.cfg, p, key); err != nil && !os.IsNotExist(err) {
				return err
			}
			return nil
		},
		Audit: func(ev map[string]any) error {
			err := auditThread(env.cfg, ev)
			if err != nil {
				fmt.Fprintf(warn, "Warning: not audited yet (kept queued): %v\n", err)
			}
			return err
		},
	}
}

// threadLogsDir is <data_dir>/logs.
func threadLogsDir(cfg *config.Config) (string, error) {
	dataDir := ""
	if cfg != nil {
		dataDir = cfg.DataDir
	}
	dd, err := datadir.New(dataDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(dd.Root(), "logs"), nil
}

// auditThread appends one line (ids only) to <data_dir>/logs/threads.jsonl.
func auditThread(cfg *config.Config, ev map[string]any) error {
	dir, err := threadLogsDir(cfg)
	if err != nil {
		return err
	}
	return threads.AppendAudit(dir, ev)
}

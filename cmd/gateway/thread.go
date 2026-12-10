package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
surface now, without waiting for retention. Titles are shown only by
'list'; nothing here is logged with a title.`,
	}
	cmd.AddCommand(threadListCmd(), threadDeleteCmd())
	return cmd
}

func threadListCmd() *cobra.Command {
	var who string
	var asJSON bool
	c := &cobra.Command{
		Use:   "list",
		Short: "List threads (all principals, or --principal)",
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
			return threadList(cmd.Context(), cmd.OutOrStdout(), db, threadPolicy(env.cfg), who, asJSON, time.Now())
		},
	}
	c.Flags().StringVar(&who, "principal", "", "Only this principal (owner or m_<name>)")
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
}

func threadList(ctx context.Context, out io.Writer, db *sql.DB, policy threads.RetentionPolicy, who string, asJSON bool, now time.Time) error {
	if ctx == nil {
		ctx = context.Background()
	}
	store := threads.NewStore(db)
	list, err := store.All(ctx, who)
	if err != nil {
		return err
	}
	days := map[string]int{}
	rows := make([]threadRow, 0, len(list))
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
		} else if t.Keep {
			r.RetentionState = threads.StateKept
		}
		if t.SessionGone {
			r.State += " (session gone)"
		}
		rows = append(rows, r)
	}
	if asJSON {
		return json.NewEncoder(out).Encode(map[string]interface{}{"threads": rows})
	}
	if len(rows) == 0 {
		fmt.Fprintln(out, "No threads.")
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "PRINCIPAL\tID\tSTATE\tMESSAGES\tARCHIVED\tEXPIRES\tRETENTION\tTITLE")
	for _, r := range rows {
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\n", r.Principal, r.ID, r.State, r.Messages,
			dash(r.ArchivedAt), dash(r.ExpiresAt), dash(threadStateText(r.RetentionState)), r.Title)
	}
	return w.Flush()
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func threadStateText(s string) string {
	if s == threads.StateWaiting {
		return "waiting for summary"
	}
	return s
}

func threadDeleteCmd() *cobra.Command {
	var who string
	var yes bool
	c := &cobra.Command{
		Use:   "delete <thread id>",
		Short: "Delete one archived thread with its session and messages now",
		Long: `Delete one archived thread now: its row, its session, the session's messages
(and their gateway.db search rows), the session surface and dead letters go in
one transaction, then its search.db rows. Open threads are refused: archive
the thread in the app first, which also stops any work running in it. Main is
never deleted. The deletion is recorded by id in <data_dir>/logs/threads.jsonl.
Clients learn of it at their next sync.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !yes {
				return errors.New("this deletes the thread's messages for good; pass --yes to confirm")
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
			res, err := threadDelete(cmd.Context(), db, searchDB, who, args[0])
			if err != nil {
				return err
			}
			if err := auditThreadDeletion(env.cfg, who, res); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "Warning: the deletion was not recorded in the audit log: %v\n", err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Deleted thread %s (%s): session and messages removed; search index rows: %d.\n",
				res.ID, res.Principal, res.Indexed)
			return nil
		},
	}
	c.Flags().StringVar(&who, "principal", principal.OwnerID, "The thread's principal (owner or m_<name>)")
	c.Flags().BoolVar(&yes, "yes", false, "Confirm the deletion")
	return c
}

// threadDeletion is what threadDelete removed.
type threadDeletion struct {
	ID, Principal, SessionKey string
	Indexed                   int
}

// threadDelete deletes one archived thread and its session in one
// gateway.db transaction (threads.Store.Delete with the same session
// deletion member purge uses), then drops its search.db rows.
func threadDelete(ctx context.Context, db, searchDB *sql.DB, who, id string) (threadDeletion, error) {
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
	tables, err := sessions.DetectDependentTables(ctx, db)
	if err != nil {
		return res, err
	}
	gone, _, err := store.Delete(ctx, who, id, func(ctx context.Context, tx *sql.Tx, key string) error {
		return sessions.DeleteSessionWithSurfaceTx(ctx, tx, key, tables)
	})
	if err != nil {
		return res, err
	}
	res = threadDeletion{ID: gone.ID, Principal: gone.Principal, SessionKey: gone.SessionKey}
	res.Indexed, err = searchdb.PurgeSessionMessages(ctx, searchDB, []string{gone.SessionKey})
	return res, err
}

// auditThreadDeletion appends one line (ids only) to
// <data_dir>/logs/threads.jsonl.
func auditThreadDeletion(cfg *config.Config, by string, d threadDeletion) error {
	dataDir := ""
	if cfg != nil {
		dataDir = cfg.DataDir
	}
	dd, err := datadir.New(dataDir)
	if err != nil {
		return err
	}
	dir := filepath.Join(dd.Root(), "logs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, "threads.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewEncoder(f).Encode(map[string]string{
		"time": time.Now().UTC().Format(time.RFC3339), "event": "thread_deleted", "by": "cli",
		"principal": d.Principal, "thread": d.ID, "session_key": d.SessionKey, "requested_for": by,
	})
}

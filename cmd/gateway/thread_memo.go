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

	"conduit/internal/brain"
	"conduit/internal/config"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/searchdb"
	"conduit/internal/threads"

	"github.com/spf13/cobra"
)

// `conduit thread memo list|show|delete`: the memos retention writes
// before it deletes an archived thread (owner decision 8). The owner's own
// memos by default; a member's need --principal m_<name> --private (their
// memos are their private data).

func threadMemoCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "memo",
		Short: "List, show or delete the memos of archived threads",
		Long: `Before retention deletes an archived thread it writes a memo of it (a short
summary). Memos outlive their threads; clients list, search and delete their
own. These commands show the owner's memos; a member's need
--principal m_<name> --private.`,
	}
	c.AddCommand(threadMemoListCmd(), threadMemoShowCmd(), threadMemoDeleteCmd())
	return c
}

// memoPrincipal checks --principal and --private.
func memoPrincipal(who string, private bool) (principal.Principal, error) {
	p, err := principal.Parse(who)
	if err != nil || !(p.IsOwner() || p.IsMember()) {
		return p, fmt.Errorf("--principal must be owner or m_<name> (got %q)", who)
	}
	if p.IsMember() && !private {
		return p, fmt.Errorf("%s's memos are their private data; add --private to read or change them", p.ID)
	}
	return p, nil
}

func memoFlags(c *cobra.Command, who *string, private *bool) {
	c.Flags().StringVar(who, "principal", principal.OwnerID, "Whose memos (owner or m_<name>)")
	c.Flags().BoolVar(private, "private", false, "With --principal m_<name>: confirm reading a member's private data")
}

// openMemoStore opens gateway.db for memo commands.
func openMemoStore() (*sql.DB, *config.Config, error) {
	env, err := loadMaintenanceEnv()
	if err != nil {
		return nil, nil, err
	}
	db, err := initDatabase(env.dbPath)
	if err != nil {
		return nil, nil, err
	}
	return db, env.cfg, nil
}

type memoRow struct {
	ID        string `json:"id"`
	Thread    string `json:"thread"`
	State     string `json:"state"`
	Kind      string `json:"kind,omitempty"`
	Coverage  string `json:"coverage"`
	CharsRead int    `json:"chars_read"`
	Total     int    `json:"total_chars"`
	Reason    string `json:"reason,omitempty"`
	Messages  int    `json:"messages"`
	Model     string `json:"model,omitempty"`
	DeletedAt string `json:"deleted_at,omitempty"`
	UpdatedAt string `json:"updated_at"`
	Title     string `json:"title"`
}

func threadMemoListCmd() *cobra.Command {
	var who, query, cursor string
	var private, asJSON bool
	var limit int
	c := &cobra.Command{
		Use:   "list",
		Short: "List memos, newest first (or search them with --query)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			p, err := memoPrincipal(who, private)
			if err != nil {
				return err
			}
			db, _, err := openMemoStore()
			if err != nil {
				return err
			}
			defer db.Close()
			return memoList(cmd.Context(), cmd.OutOrStdout(), threads.NewStore(db), p.ID, query, cursor, limit, asJSON)
		},
	}
	memoFlags(c, &who, &private)
	c.Flags().StringVar(&query, "query", "", "Search titles and summaries")
	c.Flags().StringVar(&cursor, "cursor", "", "Continue a list (the cursor the last page printed)")
	c.Flags().IntVar(&limit, "limit", 50, "Memos per page")
	c.Flags().BoolVar(&asJSON, "json", false, "JSON output")
	return c
}

func memoList(ctx context.Context, out io.Writer, store *threads.Store, who, query, cursor string, limit int, asJSON bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var list []threads.Memo
	next := ""
	var err error
	if query != "" {
		list, err = store.SearchMemos(ctx, who, query, limit)
	} else {
		list, next, err = store.Memos(ctx, who, cursor, limit)
	}
	if err != nil {
		return err
	}
	rows := make([]memoRow, 0, len(list))
	for _, m := range list {
		r := memoRow{ID: m.ID, Thread: m.ThreadID, State: m.State, Reason: m.Reason, Messages: m.MessageCount,
			Kind: m.Kind, Coverage: m.Coverage, CharsRead: m.CharsRead, Total: m.TotalChars,
			Model: m.Model, UpdatedAt: m.UpdatedAt.UTC().Format(time.RFC3339), Title: m.Title}
		if !m.DeletedAt.IsZero() {
			r.DeletedAt = m.DeletedAt.UTC().Format(time.RFC3339)
		}
		rows = append(rows, r)
	}
	if asJSON {
		return json.NewEncoder(out).Encode(map[string]interface{}{"principal": who, "memos": rows, "next": next})
	}
	if len(rows) == 0 {
		fmt.Fprintln(out, "No memos.")
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tTHREAD\tSTATE\tKIND\tCOVERAGE\tMESSAGES\tUPDATED\tTITLE")
	for _, r := range rows {
		st := r.State
		if r.Reason != "" && (r.State == threads.MemoWaiting || r.State == threads.MemoInProgress) {
			st += " (" + r.Reason + ")"
		}
		cov := fmt.Sprintf("%s %d/%d", r.Coverage, r.CharsRead, r.Total)
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", r.ID, r.Thread, st, dash(r.Kind), cov, r.Messages, r.UpdatedAt, r.Title)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if next != "" {
		fmt.Fprintf(out, "More: --cursor '%s'\n", next)
	}
	return nil
}

func threadMemoShowCmd() *cobra.Command {
	var who string
	var private, notes bool
	c := &cobra.Command{
		Use:   "show <memo id>",
		Short: "Print one memo",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := memoPrincipal(who, private)
			if err != nil {
				return err
			}
			if !threads.ValidMemoID(args[0]) {
				return fmt.Errorf("not a memo id: %q", args[0])
			}
			db, _, err := openMemoStore()
			if err != nil {
				return err
			}
			defer db.Close()
			m, err := threads.NewStore(db).Memo(cmd.Context(), p.ID, args[0])
			if err != nil {
				return fmt.Errorf("memo %s of %s: %w", args[0], p.ID, err)
			}
			printMemo(cmd.OutOrStdout(), m)
			if notes {
				fmt.Fprintf(cmd.OutOrStdout(), "\nFirst-level notes (evidence of what was read):\n%s\n", dash(m.Notes))
			}
			return nil
		},
	}
	memoFlags(c, &who, &private)
	c.Flags().BoolVar(&notes, "notes", false, "Also print the first-level notes kept as evidence")
	return c
}

func printMemo(out io.Writer, m threads.Memo) {
	fmt.Fprintf(out, "Memo:     %s\nThread:   %s (%s)\nTitle:    %s\nState:    %s\nMessages: %d\n",
		m.ID, m.ThreadID, m.Principal, m.Title, m.State, m.MessageCount)
	if m.Model != "" {
		fmt.Fprintf(out, "Model:    %s ($%.4f)\n", m.Model, m.CostUSD)
	}
	if !m.ArchivedAt.IsZero() {
		fmt.Fprintf(out, "Archived: %s\n", m.ArchivedAt.UTC().Format(time.RFC3339))
	}
	if !m.DeletedAt.IsZero() {
		fmt.Fprintf(out, "Deleted:  %s\n", m.DeletedAt.UTC().Format(time.RFC3339))
	}
	fmt.Fprintf(out, "Coverage: %s (%d of %d characters read, %d chunks)\n", m.Coverage, m.CharsRead, m.TotalChars, m.ChunksRead)
	if m.State == threads.MemoWaiting || m.State == threads.MemoInProgress {
		next := "next run"
		if !m.NextAttempt.IsZero() {
			next = m.NextAttempt.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(out, "Waiting:  %s (attempt %d, next %s)\n", dash(m.Reason), m.Attempts, next)
		return
	}
	if len(m.MediaIDs) > 0 {
		fmt.Fprintf(out, "Images:   %d kept while this memo exists\n", len(m.MediaIDs))
	}
	if m.Kind == threads.MemoKindVerbatim {
		fmt.Fprintf(out, "\nThe conversation's own messages:\n%s\n", m.Summary)
		return
	}
	fmt.Fprintf(out, "\nSummary (written by a model from the whole conversation; it may be incomplete or wrong):\n%s\n", m.Summary)
}

func threadMemoDeleteCmd() *cobra.Command {
	var who string
	var private, yes, offline bool
	c := &cobra.Command{
		Use:   "delete <memo id>",
		Short: "Delete one memo and its Brain copy",
		Long: `Delete one memo and the copy of it in its principal's Brain. A memo of a
thread that still exists only means retention writes a new memo before it
deletes that thread. The gateway may be using the memo, so this refuses to
run while the gateway is running (stop it, or pass --offline if it is not
running); clients delete their own memos with thread_memo_delete.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := memoPrincipal(who, private)
			if err != nil {
				return err
			}
			if why := agentShellReason(); why != "" {
				return fmt.Errorf("refused (%s): deleting memos is the owner's step, never the agent's", why)
			}
			if !yes {
				return errors.New("this deletes the memo for good; pass --yes to confirm")
			}
			if !offline && gatewayRunning() {
				return errors.New("the gateway is running; stop it first (or pass --offline if it is not running), or delete the memo in the app")
			}
			if !threads.ValidMemoID(args[0]) {
				return fmt.Errorf("not a memo id: %q", args[0])
			}
			db, cfg, err := openMemoStore()
			if err != nil {
				return err
			}
			defer db.Close()
			store := threads.NewStore(db)
			if m, err := store.Memo(cmd.Context(), p.ID, args[0]); err == nil && m.PurgePending {
				if env, err := loadMaintenanceEnv(); err == nil {
					if sdb := openSearchIndex(env); sdb != nil {
						_, _ = searchdb.PurgeSessionMessages(cmd.Context(), sdb, []string{m.SessionKey})
						sdb.Close()
					}
				}
			}
			m, err := store.DeleteMemo(cmd.Context(), p.ID, args[0])
			if err != nil {
				return fmt.Errorf("memo %s of %s: %w", args[0], p.ID, err)
			}
			if err := auditThread(cfg, map[string]any{"event": "memo_deleted", "by": "cli", "principal": m.Principal,
				"memo": m.ID, "thread": m.ThreadID}); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "Warning: not audited: %v\n", err)
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Deleted memo %s of %s.\n", m.ID, p.ID)
			// By its deterministic key: also a copy whose key was never
			// recorded. A missing Brain file means there is no copy.
			key := threads.MemoBrainKey(m.ID)
			if err := deleteMemoBrainCLI(cfg, p, key); err == nil {
				fmt.Fprintln(out, "Its Brain copy, if any, was deleted.")
			} else if !os.IsNotExist(err) {
				fmt.Fprintf(out, "Its Brain copy (%s) was not deleted: %v\n", key, err)
			}
			return nil
		},
	}
	memoFlags(c, &who, &private)
	c.Flags().BoolVar(&yes, "yes", false, "Confirm the deletion")
	c.Flags().BoolVar(&offline, "offline", false, "Run even though a gateway pidfile names a live process")
	return c
}

// deleteMemoBrainCLI removes a memo's Brain entry from its principal's own
// Brain (the owner's brain.db, or members/<id>/brain.db).
func deleteMemoBrainCLI(cfg *config.Config, p principal.Principal, key string) error {
	if cfg == nil {
		return errors.New("no configuration")
	}
	path := cfg.Brain.Path
	if path == "" {
		path = config.DeriveBrainDBPath(cfg.Database.Path)
	}
	if p.IsMember() {
		root, err := memberDataRoot()
		if err != nil {
			return err
		}
		path = filepath.Join(members.Dir(root), p.ID, "brain.db")
	}
	if _, err := os.Stat(path); err != nil {
		return err
	}
	opts := append(brainCLIOptions(cfg), brain.WithMaxLTMEntries(0))
	if p.IsMember() {
		opts = append(opts, brain.WithRecallEventsPath(""), brain.WithRedactedLogs(), brain.WithAutoPromote(false))
	}
	b, err := brain.New(path, opts...)
	if err != nil {
		return err
	}
	defer b.Close()
	return b.Delete(brain.WithUserID(context.Background(), "system"), key)
}

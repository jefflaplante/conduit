package main

import (
	"bufio"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"conduit/internal/tapchain"

	"github.com/spf13/cobra"
)

// The owner's side of chains a tap may run (internal/tapchain): approve
// one after reading its steps, list what is approved, revoke one. These
// are the owner's steps and are refused in the agent's shell.

func chainApproveCmd() *cobra.Command {
	var yes bool
	c := &cobra.Command{
		Use:   "approve <name>",
		Short: "Let a swipe on a list row run this chain (bound to its current content)",
		Long: `A swipe on a row of a home tile's list can run a saved chain with no agent
turn and no prompt. That is allowed only for a chain you approved, and the
approval is bound to the chain's content: if the file changes afterwards,
swipes are refused until you approve it again.

This prints the chain's steps and asks before recording the approval.

Examples:
  conduit chain approve file-mail
  conduit chain approve file-mail --yes`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if why := agentShellReason(); why != "" {
				return fmt.Errorf("refused (%s): approving a chain for taps is the owner's step, never the agent's", why)
			}
			db, cfg, err := openMemoStore()
			if err != nil {
				return err
			}
			defer db.Close()
			if cfg == nil {
				return errors.New("no config file: the chains directory is not known")
			}
			return runChainApprove(db, resolveChainsDir(cfg), args[0], yes, cmd.InOrStdin(), cmd.OutOrStdout(), time.Now())
		},
	}
	c.Flags().BoolVar(&yes, "yes", false, "Approve without asking")
	return c
}

func runChainApprove(db *sql.DB, dir, name string, yes bool, in io.Reader, out io.Writer, now time.Time) error {
	c, sum, err := tapchain.Load(dir, name)
	if err != nil {
		return fmt.Errorf("chain %q cannot be approved: %w", name, err)
	}
	fmt.Fprintf(out, "Chain:   %s\n", c.Name)
	if c.Description != "" {
		fmt.Fprintf(out, "Says:    %s\n", strings.Join(strings.Fields(c.Description), " "))
	}
	fmt.Fprintf(out, "Content: sha256 %s\n", sum)
	fmt.Fprintln(out, "Steps (each run for the swiped row; {{item_id}}, {{ref}} and {{op_id}} are filled in from it):")
	for i, s := range tapchain.Steps(c) {
		fmt.Fprintf(out, "  %d. %s\n", i+1, s.Line())
	}
	if rec, ok, err := tapchain.Lookup(db, name); err != nil {
		return tapChainTableHint(err)
	} else if ok && rec.SHA256 == sum {
		fmt.Fprintln(out, "Already approved with this content; nothing to do.")
		return nil
	} else if ok {
		fmt.Fprintln(out, "An earlier approval exists for different content; this replaces it.")
	}
	if !yes {
		fmt.Fprint(out, "A swipe will run these steps at once, with no prompt. Approve? Type yes: ")
		line, _ := bufio.NewReader(in).ReadString('\n')
		if strings.TrimSpace(strings.ToLower(line)) != "yes" {
			return errors.New("not approved")
		}
	}
	if err := tapchain.Approve(db, name, sum, tapchain.HowCLI, now); err != nil {
		return tapChainTableHint(err)
	}
	fmt.Fprintf(out, "Approved: a swipe may run chain %q until its file changes or you run `conduit chain revoke %s`.\n", name, name)
	return nil
}

func chainApprovedCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "approved",
		Short: "List the chains a swipe may run, and whether each file still matches",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, cfg, err := openMemoStore()
			if err != nil {
				return err
			}
			defer db.Close()
			dir := ""
			if cfg != nil {
				dir = resolveChainsDir(cfg)
			}
			return runChainApproved(db, dir, cmd.OutOrStdout())
		},
	}
}

func runChainApproved(db *sql.DB, dir string, out io.Writer) error {
	recs, err := tapchain.List(db)
	if err != nil {
		return tapChainTableHint(err)
	}
	if len(recs) == 0 {
		fmt.Fprintln(out, "No chain is approved for taps.")
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tAPPROVED\tHOW\tSHA256\tFILE")
	for _, r := range recs {
		state := "matches"
		if _, sum, err := tapchain.Load(dir, r.Name); err != nil {
			state = "cannot be loaded: swipes refused"
		} else if sum != r.SHA256 {
			state = "CHANGED since approval: swipes refused"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", r.Name, r.ApprovedAt.UTC().Format("2006-01-02 15:04"), r.How, r.SHA256[:min(12, len(r.SHA256))], state)
	}
	return w.Flush()
}

func chainRevokeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "revoke <name>",
		Short: "Stop swipes from running this chain",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if why := agentShellReason(); why != "" {
				return fmt.Errorf("refused (%s): revoking a chain's approval is the owner's step, never the agent's", why)
			}
			db, _, err := openMemoStore()
			if err != nil {
				return err
			}
			defer db.Close()
			had, err := tapchain.Revoke(db, args[0])
			if err != nil {
				return tapChainTableHint(err)
			}
			if !had {
				return fmt.Errorf("chain %q was not approved", args[0])
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Revoked: swipes no longer run chain %q. A tile that names it keeps its action, which is refused when swiped.\n", args[0])
			return nil
		},
	}
}

// tapChainTableHint explains the one error an upgrade can produce: the
// table is created by the gateway's migrations, which this CLI never runs.
func tapChainTableHint(err error) error {
	if err != nil && strings.Contains(err.Error(), "no such table") {
		return fmt.Errorf("%w (start the upgraded gateway once: it creates the table)", err)
	}
	return err
}

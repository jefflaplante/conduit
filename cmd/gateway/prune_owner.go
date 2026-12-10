package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"conduit/internal/config"
	"conduit/internal/housekeeping"
	"conduit/internal/maintenance"

	"github.com/spf13/cobra"
)

// `conduit token prune` and `conduit pairing prune`: the owner's way to
// apply tokens_prune / pairings_prune (policy report by default). A dry run
// unless --yes; with --yes the task runs as an owner command under the
// housekeeping lease, is recorded in the run history and its deletions in
// the deletion audit. Refused under CONDUIT_TOOL_SHELL (best effort: the
// agent's Bash tool sets it).
func newOwnerPruneCmd(task, short, long string) *cobra.Command {
	var yes, dry bool
	cmd := &cobra.Command{
		Use:   "prune",
		Short: short,
		Long:  long + "\n\nWithout --yes this is a dry run: it prints what would be deleted and changes nothing.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runOwnerPrune(cmd, task, yes && !dry)
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "delete (default: dry run)")
	cmd.Flags().BoolVar(&dry, "dry-run", false, "only print what would be deleted (the default; overrides --yes)")
	return cmd
}

func runOwnerPrune(cmd *cobra.Command, task string, apply bool) error {
	out := cmd.OutOrStdout()
	if apply && os.Getenv(config.ToolShellEnv) != "" {
		return fmt.Errorf("refused: %s deletes, and is never applied from the agent's tool shell (CONDUIT_TOOL_SHELL is set)", task)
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
	wait := leaseWait(env)
	ctx, cancel := context.WithTimeout(context.Background(), wait+10*time.Minute)
	defer cancel()
	hk := env.housekeeping(db)
	hk.NoPhaseA = true // only the named task
	var pre housekeeping.Task
	for _, t := range (&maintenance.AuthPrune{DB: db, AuditKey: func() []byte { return maintenance.AuditKeyFor(env.cfg) }}).Tasks() {
		if t.Spec().Name == task {
			pre = t
		}
	}
	runner, closeRunner, err := maintenance.NewHousekeepingRunner(ctx, hk, housekeeping.HolderID("cli"), apply, pre)
	defer closeRunner()
	if err != nil {
		return err
	}
	rep, err := runner.Run(ctx, housekeeping.Request{
		Trigger: housekeeping.TriggerCLI, Tasks: []string{task}, DryRun: !apply, Apply: apply,
		OwnerCommand: true, Host: housekeeping.HostCLI, LeaseWait: wait,
		ToolShell: os.Getenv(config.ToolShellEnv) != "",
	})
	if err != nil {
		return err
	}
	for _, r := range rep.Runs {
		prefix := ""
		if r.Run.DryRun {
			prefix = "Dry run: "
		}
		fmt.Fprintf(out, "%s%s\n", prefix, r.Run.Summary)
		for _, w := range r.Run.Warnings {
			fmt.Fprintf(out, "Warning: %s\n", w)
		}
		if r.Run.Outcome == housekeeping.OutcomeFailed {
			return fmt.Errorf("%s failed", task)
		}
	}
	if !apply {
		fmt.Fprintln(out, "Nothing was deleted; run again with --yes to delete.")
	}
	return nil
}

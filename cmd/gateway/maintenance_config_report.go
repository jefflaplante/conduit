package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"conduit/internal/maintenance"

	"github.com/spf13/cobra"
)

var maintenanceConfigReportCmd = &cobra.Command{
	Use:   "config-report",
	Short: "List stale config items: unknown keys, old config copies, dead cron jobs, prunable tokens and pairings",
	Long: `List things that rot in the config and its companions, each with the command or step that fixes it.

It never changes anything: unknown config keys, config copies older than 30 days, cron jobs that are
disabled for 30 days, one-shot and already run, failing for 10 runs or 7 days, or idle for 30 days,
tokens and pairing codes tokens_prune/pairings_prune would delete, and removed members whose directory
is still there (as a count).`,
	Args: cobra.NoArgs,
	RunE: showConfigReport,
}

func init() {
	maintenanceCmd.AddCommand(maintenanceConfigReportCmd)
}

func showConfigReport(cmd *cobra.Command, _ []string) error {
	env, err := loadMaintenanceEnv()
	if err != nil {
		return err
	}
	db, err := initDatabase(env.dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rep := maintenance.BuildConfigReport(ctx, env.housekeeping(db), time.Now())
	out := cmd.OutOrStdout()
	if maintenanceJSONOutput {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	printConfigReport(out, rep)
	return nil
}

func printConfigReport(out io.Writer, rep *maintenance.ConfigReport) {
	if len(rep.Findings) == 0 {
		fmt.Fprintln(out, "Nothing to tidy.")
	}
	area := ""
	for _, f := range rep.Findings {
		if f.Area != area {
			area = f.Area
			fmt.Fprintf(out, "\n[%s]\n", area)
		}
		fmt.Fprintf(out, "  %s: %s\n", f.Item, f.Detail)
		if f.Fix != "" {
			fmt.Fprintf(out, "      fix: %s\n", f.Fix)
		}
	}
	for _, n := range rep.NotChecked {
		fmt.Fprintf(out, "Not checked: %s\n", n)
	}
	fmt.Fprintln(out, "\nThis report changes nothing.")
}

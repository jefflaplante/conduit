package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"conduit/internal/installinv"

	"github.com/spf13/cobra"
)

var (
	quarantineApply bool
	quarantineYes   bool
	quarantineJSON  bool
	quarantinePaths []string
	restoreApply    bool
)

var installQuarantineCmd = &cobra.Command{
	Use:   "quarantine",
	Short: "Move leftover files aside (dry run unless --apply; nothing is deleted)",
	Long: `Take a fresh inventory and move its cruft entries into <root>/` + installinv.QuarantineDir + `/<stamp>/,
keeping each file's path below its root, with a manifest that ` + "`conduit install restore`" + ` reads.

Without --apply it only prints what would move. Nothing is ever deleted or overwritten: a move is a
rename inside the same root, so it costs no disk space and frees none. Free the space yourself by
deleting the quarantine directory once nothing was missed.

By default every cruft entry moves. With --path only the
named entries move; a path must be an entry as ` + "`conduit install inventory --all`" + ` lists it, of class
cruft or unknown. What Conduit owns, what something live names and workspace content never move.

--apply is refused from the agent's shell.`,
	Args: cobra.NoArgs,
	RunE: runInstallQuarantine,
}

var installRestoreCmd = &cobra.Command{
	Use:   "restore [stamp]",
	Short: "Move quarantined files back (dry run unless --apply); with no stamp, list the runs",
	Args:  cobra.MaximumNArgs(1),
	RunE:  runInstallRestore,
}

func init() {
	f := installQuarantineCmd.Flags()
	f.BoolVar(&quarantineApply, "apply", false, "move the files (default: print the plan)")
	f.BoolVar(&quarantineYes, "yes", false, "with --apply, do not ask for confirmation")
	f.BoolVar(&quarantineJSON, "json", false, "print the plan or result as JSON")
	f.StringArrayVar(&quarantinePaths, "path", nil, "move only this inventory entry (repeatable; cruft or unknown)")
	for _, c := range []*cobra.Command{installQuarantineCmd, installRestoreCmd} {
		c.Flags().StringArrayVar(&installRoots, "root", nil, "another directory, as name=path (repeatable)")
		c.Flags().StringArrayVar(&installUnitFiles, "unit-file", nil, "systemd unit file to read for paths")
		c.Flags().BoolVar(&installNoCrontab, "no-crontab", false, "do not run `crontab -l`")
	}
	installRestoreCmd.Flags().BoolVar(&restoreApply, "apply", false, "move the files back (default: print the plan)")
	installCmd.AddCommand(installQuarantineCmd, installRestoreCmd)
}

// installReport builds the inventory the way `install inventory` does.
func installReport() (*installinv.Report, installinv.Options, error) {
	env, err := loadMaintenanceEnv()
	if err != nil {
		return nil, installinv.Options{}, err
	}
	if env.cfg == nil {
		return nil, installinv.Options{}, fmt.Errorf("this needs the gateway's config file (use --config)")
	}
	opts, notes, err := installOptions(env)
	if err != nil {
		return nil, opts, err
	}
	rep, err := installinv.Build(opts, time.Now())
	if err != nil {
		return nil, opts, err
	}
	rep.Notes = append(notes, rep.Notes...)
	return rep, opts, nil
}

func runInstallQuarantine(cmd *cobra.Command, _ []string) error {
	out := cmd.OutOrStdout()
	if quarantineApply {
		if why := agentShellReason(); why != "" {
			return fmt.Errorf("refused: %s. Moving install files is the owner's step; run it in your own terminal", why)
		}
	}
	rep, _, err := installReport()
	if err != nil {
		return err
	}
	now := time.Now()
	plan, err := installinv.PlanQuarantine(rep, quarantinePaths, installinv.Stamp(now))
	if err != nil {
		return err
	}
	if !quarantineApply {
		if quarantineJSON {
			return printJSON(out, plan)
		}
		printQuarantinePlan(out, plan, false)
		if len(plan.Moves) > 0 {
			fmt.Fprintln(out, "\nDry run: nothing moved. Run again with --apply to move these.")
		}
		return nil
	}
	if len(plan.Moves) == 0 {
		printQuarantinePlan(out, plan, false)
		return nil
	}
	if !quarantineYes {
		if !stdinIsTerminal() {
			return errors.New("stdin is not a terminal: run this in a terminal to confirm, or pass --yes")
		}
		printQuarantinePlan(out, plan, false)
		fmt.Fprintf(out, "\nMove these %d entries aside? Type yes to move: ", len(plan.Moves))
		line, _ := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
		if strings.TrimSpace(strings.ToLower(line)) != "yes" {
			return errors.New("not confirmed: nothing moved")
		}
	}
	done, applyErr := plan.Apply(rep, now)
	if quarantineJSON {
		if err := printJSON(out, done); err != nil {
			return err
		}
	} else {
		printQuarantinePlan(out, done, true)
		fmt.Fprintf(out, "\nUndo with: conduit install restore %s --apply\n", done.Stamp)
	}
	if applyErr != nil {
		return applyErr
	}
	for _, m := range done.Moves {
		if m.Error != "" {
			return errors.New("some entries were not moved")
		}
	}
	return nil
}

func printJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func printQuarantinePlan(out io.Writer, plan *installinv.Plan, applied bool) {
	verb := "would move"
	if applied {
		verb = "moved"
	}
	var n int
	var total int64
	for _, m := range plan.Moves {
		if m.Error != "" {
			fmt.Fprintf(out, "FAILED  %s: %s\n", m.From, m.Error)
			continue
		}
		n++
		total += m.Bytes
		fmt.Fprintf(out, "%9s  %s\n           %s\n", humanBytes(m.Bytes), m.From, m.Reason)
	}
	for _, s := range plan.Skips {
		fmt.Fprintf(out, "SKIPPED %s: %s\n", s.Path, s.Why)
	}
	fmt.Fprintf(out, "\n%s %d entries, %s, into <root>/%s\n", verb, n, humanBytes(total), filepath.Join(installinv.QuarantineDir, plan.Stamp))
}

func runInstallRestore(cmd *cobra.Command, args []string) error {
	out := cmd.OutOrStdout()
	if restoreApply {
		if why := agentShellReason(); why != "" {
			return fmt.Errorf("refused: %s. Moving install files is the owner's step; run it in your own terminal", why)
		}
	}
	env, err := loadMaintenanceEnv()
	if err != nil {
		return err
	}
	if env.cfg == nil {
		return fmt.Errorf("this needs the gateway's config file (use --config)")
	}
	opts, _, err := installOptions(env)
	if err != nil {
		return err
	}
	stamp := ""
	if len(args) == 1 {
		stamp = args[0]
		if stamp != filepath.Base(stamp) || strings.HasPrefix(stamp, ".") {
			return fmt.Errorf("%q is not a run's stamp", stamp)
		}
	}
	manifests, err := installinv.FindManifests(opts.Roots, stamp)
	if err != nil {
		return err
	}
	if len(manifests) == 0 {
		fmt.Fprintln(out, "No quarantine run found.")
		return nil
	}
	if stamp == "" {
		for _, p := range manifests {
			mf, err := installinv.ReadManifest(p)
			if err != nil {
				fmt.Fprintf(out, "%s: %v\n", p, err)
				continue
			}
			var total int64
			for _, m := range mf.Moves {
				total += m.Bytes
			}
			fmt.Fprintf(out, "%s  %-9s %3d entries %9s  %s\n", mf.Stamp, mf.Root, len(mf.Moves), humanBytes(total), filepath.Dir(p))
		}
		return nil
	}
	if restoreApply && len(args) == 0 {
		return errors.New("name the run to restore")
	}
	failed := false
	for _, p := range manifests {
		moves, err := installinv.Restore(p, restoreApply)
		if err != nil {
			return err
		}
		for _, m := range moves {
			switch {
			case m.Error != "":
				failed = true
				fmt.Fprintf(out, "KEPT    %s: %s\n", m.To, m.Error)
			case restoreApply:
				fmt.Fprintf(out, "restored %s\n", m.From)
			default:
				fmt.Fprintf(out, "would restore %s\n", m.From)
			}
		}
	}
	if !restoreApply {
		fmt.Fprintln(out, "\nDry run: nothing moved. Run again with --apply.")
		return nil
	}
	if failed {
		return errors.New("some entries were not restored")
	}
	return nil
}

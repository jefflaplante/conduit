package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"

	"conduit/internal/config"
	"conduit/internal/settings"

	"github.com/spf13/cobra"
)

// `conduit config lint` and `conduit config fmt`: check and lay out the
// config file from its text. Both work on any file (default: --config), and
// neither needs the gateway or its databases (lint reads the runtime
// settings of the file's gateway.db when there is one).

func configLintCmd() *cobra.Command {
	var asJSON, strict bool
	cmd := &cobra.Command{
		Use:   "lint [file]",
		Short: "Check the config file for errors, unknown and deprecated keys",
		Long: `Check a config file (default: --config) and change nothing.

Errors (exit status 1): invalid JSON with line and column, a key that appears
twice in one object, a value of the wrong JSON type, and anything the gateway's
own load and validation refuse.

Warnings (exit status 1 only with --strict): unknown keys, which are ignored at
load (with the nearest known key when it looks like a typo); deprecated keys
that are accepted but no longer honoured; AI routing the router refuses;
${VAR} references that are unset here or sit in a key that is never expanded;
a config file readable by other users; a file that differs from the approved
snapshot (the gateway will not start until ` + "`conduit config accept`" + `); a key
whose value a runtime setting in gateway.db overrides (docs/settings.md).

Info: disabled sections that still carry settings, and layout that
` + "`conduit config fmt`" + ` would change.

Findings name keys and lines, never values. ${VAR} references are judged in
this shell's environment plus the config's secrets_file.`,
		Example: `  conduit --config ~/app/config.json config lint
  conduit config lint --strict --json candidate.json`,
		Args:          cobra.MaximumNArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runConfigLint(cmd.OutOrStdout(), configFileArg(args), asJSON, strict)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the report as JSON")
	cmd.Flags().BoolVar(&strict, "strict", false, "exit non-zero on warnings too")
	return cmd
}

func configFmtCmd() *cobra.Command {
	var write, check bool
	cmd := &cobra.Command{
		Use:   "fmt [file]",
		Short: "Print the config file in the canonical layout (--write to replace it)",
		Long: `Lay out a config file (default: --config): two-space indent, one key or list
element per line, one trailing newline.

Only whitespace changes. Key order, numbers, strings, ${VAR} references and
unknown keys come back byte for byte: the file's text is reformatted, the
parsed config is never written.

Without flags the result goes to standard output. --check prints nothing and
exits 1 when the file is not in this layout. --write replaces the file
atomically (the previous content is kept as <file>.bak) and refuses to run
from the agent's own shell. The gateway compares the config with its approved
snapshot byte for byte, so after --write run ` + "`conduit config accept`" + `; it
will show no key changes.`,
		Example: `  conduit --config ~/app/config.json config fmt --check
  conduit --config ~/app/config.json config fmt --write`,
		Args:          cobra.MaximumNArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if write && check {
				return errors.New("--write and --check are mutually exclusive")
			}
			return runConfigFmt(cmd.OutOrStdout(), configFileArg(args), write, check, agentShellReason())
		},
	}
	cmd.Flags().BoolVarP(&write, "write", "w", false, "replace the file instead of printing")
	cmd.Flags().BoolVar(&check, "check", false, "exit 1 when the file is not formatted; print nothing")
	return cmd
}

func configFileArg(args []string) string {
	if len(args) == 1 {
		return args[0]
	}
	return cfgFile
}

func runConfigLint(out io.Writer, path string, asJSON, strict bool) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	var rep *config.LintReport
	quietly(func() {
		rep = config.Lint(raw)
		lintFileState(rep, path, raw)
		lintRuntimeSettings(rep, path)
	})
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			return err
		}
	} else {
		printLintReport(out, path, rep)
	}
	switch {
	case rep.Errors > 0:
		return fmt.Errorf("%s: %d error(s), %d warning(s)", path, rep.Errors, rep.Warnings)
	case strict && rep.Warnings > 0:
		return fmt.Errorf("%s: %d warning(s) (--strict)", path, rep.Warnings)
	}
	return nil
}

// lintFileState adds what only the file on disk shows: its mode and whether
// it is the config the owner approved.
func lintFileState(rep *config.LintReport, path string, raw []byte) {
	if st, err := os.Stat(path); err == nil && st.Mode().Perm()&0o077 != 0 {
		rep.Add(config.LintFinding{Severity: config.LintWarning, Code: "file_mode",
			Message: fmt.Sprintf("the file is mode %04o: other users on this host can read it, and a config can hold credentials", st.Mode().Perm()),
			Fix:     "chmod 600 " + path})
	}
	if rep.Errors > 0 {
		return // it does not load, so there is no state directory to ask
	}
	snap, problem := config.ReadApprovedSnapshot(path, acceptStateDir(path))
	switch {
	case problem != "":
		rep.Add(config.LintFinding{Severity: config.LintWarning, Code: "unapproved",
			Message: "the approved snapshot cannot be used (" + problem + "): the gateway will not start with this file",
			Fix:     "conduit config accept"})
	case snap != nil && !bytes.Equal(snap, raw):
		rep.Add(config.LintFinding{Severity: config.LintWarning, Code: "unapproved",
			Message: "the file differs from the approved snapshot: the gateway will not start with it until it is approved",
			Fix:     "conduit config accept"})
	}
}

// LintRuntimeOverride: the file sets a runtime key that a row in gateway.db
// overrides with another value, so the file's value has no effect.
const lintRuntimeOverride = "runtime_override"

// lintRuntimeSettings adds one warning per config key left in the file
// that a stored runtime setting overrides (internal/settings: the database
// wins). A missing database or settings table means there is nothing to
// say; a database that cannot be read is named under "not checked".
func lintRuntimeSettings(rep *config.LintReport, path string) {
	if rep.Errors > 0 {
		return // the file does not load, so its database is not known
	}
	env, err := openSettings(path, false)
	if err != nil {
		rep.NotChecked = append(rep.NotChecked, "runtime settings that override this file: "+err.Error())
		return
	}
	defer env.close()
	ctx := context.Background()
	if env.store == nil || !settings.HasSchema(ctx, env.db) {
		return
	}
	rows, err := env.rows(ctx)
	if err != nil {
		rep.NotChecked = append(rep.NotChecked, "runtime settings that override this file: "+err.Error())
		return
	}
	res, err := settings.Overlay(env.file, rows)
	if err != nil {
		return
	}
	for _, r := range res.Shadowed {
		msg := "a runtime setting in gateway.db overrides this key with a different value: the value in the file has no effect"
		if r.Deleted {
			msg = "a runtime setting in gateway.db removes this key: the value in the file has no effect"
		}
		rep.Add(config.LintFinding{Severity: config.LintWarning, Code: lintRuntimeOverride, Path: r.Key(), Message: msg,
			Fix: "remove the key from the file, or `conduit settings unset " + r.Key() + "` so the file's value applies again"})
	}
}

func printLintReport(out io.Writer, path string, rep *config.LintReport) {
	for _, f := range rep.Findings {
		loc := path
		if f.Line > 0 {
			loc = fmt.Sprintf("%s:%d", path, f.Line)
		}
		key := ""
		if f.Path != "" {
			key = f.Path + ": "
		}
		fmt.Fprintf(out, "%s: %s [%s] %s%s\n", loc, f.Severity, f.Code, key, f.Message)
		if f.Fix != "" {
			fmt.Fprintf(out, "    fix: %s\n", f.Fix)
		}
	}
	for _, n := range rep.NotChecked {
		fmt.Fprintf(out, "not checked: %s\n", n)
	}
	if len(rep.Findings) == 0 {
		fmt.Fprintf(out, "%s: no findings\n", path)
		return
	}
	fmt.Fprintf(out, "%d error(s), %d warning(s), %d info\n", rep.Errors, rep.Warnings, rep.Infos)
}

func runConfigFmt(out io.Writer, path string, write, check bool, agentShell string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	formatted, err := config.FormatDocument(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	same := bytes.Equal(raw, formatted)
	switch {
	case check:
		if !same {
			return fmt.Errorf("%s is not formatted (run `conduit config fmt --write`)", path)
		}
		return nil
	case !write:
		_, err := out.Write(formatted)
		return err
	case same:
		fmt.Fprintf(out, "%s is already formatted.\n", path)
		return nil
	case agentShell != "":
		return fmt.Errorf("refusing to rewrite the config from inside the gateway's own tools (%s); run it yourself in a terminal", agentShell)
	}
	backup, err := config.ReplaceFile(path, formatted, raw)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Formatted %s (previous content kept at %s).\n", path, backup)
	if snap, _ := config.ReadApprovedSnapshot(path, acceptStateDir(path)); snap != nil {
		fmt.Fprintf(out, "The gateway will not start with it until you run `conduit config accept`; it will show no key changes.\n")
	}
	return nil
}

// quietly runs fn with the standard logger and standard output silenced:
// loading a config logs its own warnings and prints one, and lint reports
// the same things as findings (and must keep --json output clean).
func quietly(fn func()) {
	prevLog := log.Writer()
	log.SetOutput(io.Discard)
	prevOut := os.Stdout
	if null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0); err == nil {
		os.Stdout = null
		defer null.Close()
	}
	defer func() {
		os.Stdout = prevOut
		log.SetOutput(prevLog)
	}()
	fn()
}

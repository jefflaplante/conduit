package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"conduit/internal/ai"
	"conduit/internal/prompteval"

	"github.com/spf13/cobra"
)

// The prompt commands measure the system prompt and the tool schemas
// (internal/prompteval, docs/prompt-eval.md). capture and diff are free;
// run calls the model it is given; calls reads a log.
func init() {
	prompt := &cobra.Command{
		Use:   "prompt",
		Short: "Measure the system prompt and the tool schemas",
		Long: `Compare what two builds send to the model, and what the model makes of it.

  conduit eval prompt capture --ref main --out before.json
  conduit eval prompt capture --out after.json
  conduit eval prompt diff before.json after.json
  conduit eval prompt run before.json after.json --model provider/model
  conduit eval prompt calls --split 2026-01-31T09:00:00Z

See docs/prompt-eval.md.`,
	}
	prompt.AddCommand(promptCaptureCmd(), promptDiffCmd(), promptRunCmd(), promptReportCmd(), promptCallsCmd())
	evalCmd.AddCommand(prompt)
}

func promptCaptureCmd() *cobra.Command {
	var binary, ref, label, out, workspace, pluginSet string
	var fromConfig, onDemand bool
	cmd := &cobra.Command{
		Use:   "capture",
		Short: "Save the system prompt and tools a build sends",
		Long: `Run a build in a throwaway directory against a fake model and save the system
prompt and the tools array it sends for a chat message. Nothing of the real
install is read, unless you ask for it, or written, and no model is called.

The build is this binary, another one (--binary) or a git revision that is
built first (--ref; run it in the repository).

By default the workspace and the config are synthetic. --workspace copies the
.md files at the top of a workspace, and --from-config takes the agent section
and the enabled tools from the config. The file then holds your own text: it
is written readable by you only, and must not be committed.

A set of synthetic plugins the size of a well-used install is loaded, because
a model finds the right tool less easily among two hundred than among thirty.
--plugins DIR loads your own instead, from their manifests (<plugin>.json, each
the output of "<plugin> conduit manifest"); none is run. --plugins none leaves
them out. --on-demand sets on_demand for all of them. Skills and tools that
need an outside service are not in a capture.`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts := prompteval.CaptureOptions{Binary: binary, Label: label, Workspace: workspace,
				Plugins: pluginSet, OnDemand: onDemand, Log: cmd.ErrOrStderr()}
			switch {
			case binary != "" && ref != "":
				return errors.New("give --binary or --ref, not both")
			case ref != "":
				built, cleanup, err := buildRef(cmd.Context(), ref, cmd.ErrOrStderr())
				if err != nil {
					return err
				}
				defer cleanup()
				opts.Binary = built
				if opts.Label == "" {
					opts.Label = ref
				}
			case binary == "":
				self, err := os.Executable()
				if err != nil {
					return err
				}
				opts.Binary = self
			}
			if fromConfig {
				cfg, err := loadExistingConfig(cfgFile)
				if err != nil {
					return err
				}
				opts.Agent, opts.Tools = cfg.Agent, cfg.Tools.EnabledTools
			}
			if opts.Label == "" {
				opts.Label = strings.TrimSuffix(filepath.Base(out), ".json")
			}
			c, err := prompteval.RunCapture(cmd.Context(), opts)
			if err != nil {
				return err
			}
			if err := prompteval.SaveCapture(out, c); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s: system prompt %d characters, %d tools with %d characters (%s)\n",
				out, len([]rune(c.System)), len(c.Tools), c.ToolChars(), c.Hash())
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&out, "out", "", "file to write (required)")
	f.StringVar(&binary, "binary", "", "conduit binary to capture (default: this one)")
	f.StringVar(&ref, "ref", "", "git revision to build and capture")
	f.StringVar(&label, "label", "", "name in reports (default: the revision, else the file name)")
	f.StringVar(&workspace, "workspace", "", "workspace whose .md files to use instead of synthetic ones")
	f.BoolVar(&fromConfig, "from-config", false, "use the agent section and enabled tools of --config")
	f.StringVar(&pluginSet, "plugins", prompteval.PluginsSynthetic, "plugins to load: synthetic, none, or a directory of manifests")
	f.BoolVar(&onDemand, "on-demand", false, "load them with on_demand")
	_ = cmd.MarkFlagRequired("out")
	return cmd
}

// buildRef builds a revision of the repository in the working directory from
// a temporary worktree.
func buildRef(ctx context.Context, ref string, progress io.Writer) (string, func(), error) {
	dir, err := os.MkdirTemp("", "conduit-prompt-build-")
	if err != nil {
		return "", nil, err
	}
	tree := filepath.Join(dir, "src")
	cleanup := func() {
		_ = exec.Command("git", "worktree", "remove", "--force", tree).Run()
		_ = os.RemoveAll(dir)
	}
	bin := filepath.Join(dir, "conduit")
	for _, step := range []struct {
		dir  string
		args []string
	}{
		{"", []string{"git", "worktree", "add", "--quiet", "--detach", tree, ref}},
		{tree, []string{"go", "build", "-o", bin, "./cmd/gateway"}},
	} {
		fmt.Fprintln(progress, strings.Join(step.args, " "))
		c := exec.CommandContext(ctx, step.args[0], step.args[1:]...)
		c.Dir, c.Stdout, c.Stderr = step.dir, progress, progress
		if err := c.Run(); err != nil {
			cleanup()
			return "", nil, fmt.Errorf("%s: %w", strings.Join(step.args[:2], " "), err)
		}
	}
	return bin, cleanup, nil
}

func promptDiffCmd() *cobra.Command {
	return &cobra.Command{
		Use:          "diff <before.json> <after.json>",
		Short:        "Show what changed between two captures",
		Args:         cobra.ExactArgs(2),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			captures, err := loadCaptures(args)
			if err != nil {
				return err
			}
			fmt.Fprint(cmd.OutOrStdout(), prompteval.Diff(captures[0], captures[1]))
			return nil
		},
	}
}

// promptRun is the file a run writes: everything a report needs.
type promptRun struct {
	Trials []*prompteval.Trial      `json:"trials"`
	Speed  []prompteval.SpeedSample `json:"speed,omitempty"`
}

func promptRunCmd() *cobra.Command {
	var model, provider, cases, out string
	var only []string
	var trials, parallel, speed int
	cmd := &cobra.Command{
		Use:   "run <capture.json> [second-capture.json]",
		Short: "Ask a real model the cases with each capture and compare",
		Long: `Send every case to the model with each capture's system prompt and tools, and
report how often it did the right thing, how many model calls and tokens it
took, and how fast it answered. The second capture is compared with the first.

This calls the model: cases x trials x captures conversations of one to ten
calls each, plus the speed conversation. No tool is ever run; each call is
checked against its schema and answered from the case. Interrupt it and it
reports on what it has.`,
		Args:         cobra.RangeArgs(1, 2),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			captures, err := loadCaptures(args)
			if err != nil {
				return err
			}
			list, err := prompteval.LoadCases(cases)
			if err != nil {
				return err
			}
			if list, err = selectCases(list, only); err != nil {
				return err
			}
			list, skipped := prompteval.Answerable(list, captures)
			if len(skipped) > 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "%d cases skipped: a capture lacks the tools they are about\n", len(skipped))
			}
			if len(list) == 0 && trials > 0 {
				return errors.New("no case can be asked with these captures")
			}
			if trials < 0 || speed < 0 || trials+speed == 0 {
				return errors.New("--trials and --speed-rounds cannot be negative or both 0")
			}
			cfg, err := loadExistingConfig(cfgFile)
			if err != nil {
				return err
			}
			p, err := evalProviderFromConfig(cfg, provider, model)
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			log.SetOutput(io.Discard) // the providers log every request

			progress := cmd.ErrOrStderr()
			run := &promptRun{}
			start := time.Now()
			if trials > 0 {
				total := len(list) * trials * len(captures)
				fmt.Fprintf(progress, "%d conversations with %s\n", total, model)
				n := 0
				r := &prompteval.Runner{Provider: p, Model: model, Trials: trials, Parallel: parallel, Done: func(t *prompteval.Trial) {
					n++
					result := "ok"
					if t.Error != "" {
						result = "provider error: " + t.Error
					} else if !t.Passed {
						result = "failed: " + t.Failures[0]
					}
					fmt.Fprintf(progress, "%d/%d %s, %s: %s\n", n, total, t.Case, t.Capture, result)
				}}
				run.Trials, err = r.Run(ctx, captures, list)
				if err != nil && ctx.Err() == nil {
					return err
				}
			}
			var speedErr error
			if speed > 0 && ctx.Err() == nil {
				fmt.Fprintln(progress, "speed conversation")
				run.Speed, speedErr = prompteval.Speed(ctx, p, model, captures, speed, nil)
			}
			if out != "" {
				raw, err := json.MarshalIndent(run, "", " ")
				if err != nil {
					return err
				}
				if err := os.WriteFile(out, append(raw, '\n'), 0o600); err != nil {
					return err
				}
			}
			w := cmd.OutOrStdout()
			fmt.Fprint(w, prompteval.Report(captures, run.Trials, run.Speed))
			fmt.Fprintf(w, "\nTook %s.%s\n", time.Since(start).Round(time.Second), spentLine(ai.NewPricingResolverFromConfig(cfg.AI), p.Name(), model, run.Trials))
			if ctx.Err() != nil {
				fmt.Fprintln(w, "Interrupted: the numbers cover only the conversations that finished.")
				return nil
			}
			if speedErr != nil {
				return fmt.Errorf("speed conversation: %w", speedErr)
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&model, "model", "", "model to ask, as provider/model (required)")
	f.StringVar(&provider, "provider", "", "provider in the config (default: the part of --model before the slash)")
	f.StringVar(&cases, "cases", "", "directory of .yaml case files (default: the built-in cases)")
	f.StringSliceVar(&only, "only", nil, "run only these case ids or categories")
	f.IntVar(&trials, "trials", 5, "times each case is asked per capture; 0 = only the speed conversation")
	f.IntVar(&parallel, "parallel", 4, "conversations at a time")
	f.IntVar(&speed, "speed-rounds", 4, "times the speed conversation runs per capture; 0 = skip it")
	f.StringVar(&out, "out", "", "also save every trial as JSON, for eval prompt report")
	_ = cmd.MarkFlagRequired("model")
	return cmd
}

func promptReportCmd() *cobra.Command {
	return &cobra.Command{
		Use:          "report <run.json> <capture.json> [second-capture.json]",
		Short:        "Print the report of a saved run again",
		Args:         cobra.RangeArgs(2, 3),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			captures, err := loadCaptures(args[1:])
			if err != nil {
				return err
			}
			raw, err := os.ReadFile(args[0])
			if err != nil {
				return err
			}
			run := &promptRun{}
			if err := json.Unmarshal(raw, run); err != nil {
				return fmt.Errorf("%s: %w", args[0], err)
			}
			fmt.Fprint(cmd.OutOrStdout(), prompteval.Report(captures, run.Trials, run.Speed))
			return nil
		},
	}
}

func promptCallsCmd() *cobra.Command {
	var split, path, model string
	var days int
	cmd := &cobra.Command{
		Use:   "calls",
		Short: "Compare real traffic before and after a moment, from the LLM call log",
		Long: `Read the gateway's call log (metadata only, no text) and compare your own
turns before and after --split: tokens served from cache, time to first text,
model calls per turn. It calls no model and writes nothing.

The two sides are different conversations, so this shows whether caching and
speed moved in practice. Whether answers got better is what eval prompt run
is for.`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			at, err := time.Parse(time.RFC3339, split)
			if err != nil {
				return fmt.Errorf("--split: %w", err)
			}
			if path == "" {
				cfg, err := loadExistingConfig(cfgFile)
				if err != nil {
					return err
				}
				if path, err = ai.CallLogPath(cfg.AI.CallLog, cfg.DataDir); err != nil {
					return err
				}
			}
			window := time.Duration(days) * 24 * time.Hour
			records, err := prompteval.ReadCallLog(path, func(r ai.CallRecord) bool {
				ts, err := time.Parse(time.RFC3339, r.TS)
				return err == nil && ts.After(at.Add(-window)) && ts.Before(at.Add(window)) &&
					(model == "" || r.Model == model || r.Provider+"/"+r.Model == model)
			})
			if err != nil {
				return err
			}
			fmt.Fprint(cmd.OutOrStdout(), prompteval.CallsReport(records, at))
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&split, "split", "", "the moment to compare around, RFC 3339 (required)")
	f.IntVar(&days, "days", 7, "days to read on each side")
	f.StringVar(&model, "model", "", "only calls of this model (name or provider/name)")
	f.StringVar(&path, "log", "", "call log file (default: from the config)")
	_ = cmd.MarkFlagRequired("split")
	return cmd
}

func loadCaptures(paths []string) ([]*prompteval.Capture, error) {
	var out []*prompteval.Capture
	for _, p := range paths {
		c, err := prompteval.LoadCapture(p)
		if err != nil {
			return nil, err
		}
		for _, other := range out {
			if other.Label == c.Label {
				return nil, fmt.Errorf("both captures are labelled %q; capture one again with another --label", c.Label)
			}
		}
		out = append(out, c)
	}
	return out, nil
}

func selectCases(list []*prompteval.Case, only []string) ([]*prompteval.Case, error) {
	if len(only) == 0 {
		return list, nil
	}
	var out []*prompteval.Case
	for _, want := range only {
		found := false
		for _, c := range list {
			if c.ID == want || c.Category == want {
				out = append(out, c)
				found = true
			}
		}
		if !found {
			return nil, fmt.Errorf("no case or category %q", want)
		}
	}
	return out, nil
}

// spentLine prices the run when the model has a known price.
func spentLine(prices *ai.PricingResolver, provider, model string, trials []*prompteval.Trial) string {
	var u ai.Usage
	for _, t := range trials {
		u.Add(t.Usage)
	}
	cost, known := prices.Cost(provider, model, u)
	if !known || len(trials) == 0 {
		return ""
	}
	return fmt.Sprintf(" The cases cost about $%.2f.", cost)
}

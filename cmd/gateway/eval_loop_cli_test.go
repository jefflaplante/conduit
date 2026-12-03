package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// evalLoopStrategy writes a strategy file into dir and returns its path.
// Paths inside the strategy are relative to the strategy file's directory.
func evalLoopStrategy(t *testing.T, dir, axis, candidate string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "strategy.md")
	body := "---\n" +
		"objective: \"Tighten the answer without loosening the deny gate\"\n" +
		"thresholds:\n" +
		"  max_score_drop: 0.1\n" +
		"max_iterations: 3\n" +
		"mutation:\n" +
		"  axis: " + axis + "\n" +
		"  candidate: " + candidate + "\n" +
		"keep_rule: only-if-strictly-better\n" +
		"---\n# prose\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestEvalCLILoopFlagWiring pins the flag contract of `eval loop`: every flag
// is registered with the documented default, so the multi-iteration mode can
// be wired later without a flag-compatibility break.
func TestEvalCLILoopFlagWiring(t *testing.T) {
	resetEvalCLIFlags()
	defer resetEvalCLIFlags()

	cmd, _, err := rootCmd.Find([]string{"eval", "loop"})
	if err != nil {
		t.Fatalf("eval loop not registered under eval: %v", err)
	}
	if cmd.Name() != "loop" {
		t.Fatalf("found command %q, want loop", cmd.Name())
	}
	for flag, want := range map[string]string{
		"strategy":      "",
		"baseline":      "",
		"corpus":        "internal/eval/testdata/corpus",
		"one-iteration": "false",
		"judge":         "stub",
	} {
		f := cmd.Flags().Lookup(flag)
		if f == nil {
			t.Errorf("eval loop missing --%s flag", flag)
			continue
		}
		if got := f.DefValue; got != want {
			t.Errorf("--%s default = %q, want %q", flag, got, want)
		}
	}
	// --one-iteration must be a bool: it is a mode switch, not a value.
	if f := cmd.Flags().Lookup("one-iteration"); f != nil && f.Value.Type() != "bool" {
		t.Errorf("--one-iteration type = %q, want bool", f.Value.Type())
	}
}

// TestEvalCLILoopRequiresOneIteration: without --one-iteration the command
// must refuse rather than silently run something else. Multi-iteration mode
// is explicitly out of scope (bd-18u P2) and the error must say so.
func TestEvalCLILoopRequiresOneIteration(t *testing.T) {
	resetEvalCLIFlags()
	defer resetEvalCLIFlags()

	dir := t.TempDir()
	strategy := evalLoopStrategy(t, dir, "corpus/fixture.md", "candidate/fixture.md")
	out, err := runEvalCLI(t, "loop", "--strategy", strategy, "--baseline", "x.jsonl", "--corpus", "testdata/eval-cli/pass")
	if err == nil {
		t.Fatalf("eval loop without --one-iteration must error; output:\n%s", out)
	}
	var ee exitError
	if !errors.As(err, &ee) || ee.code != 2 {
		t.Errorf("want exitError code 2, got %T %v", err, err)
	}
	if !strings.Contains(err.Error(), "--one-iteration") {
		t.Errorf("error %q should name the missing --one-iteration flag", err.Error())
	}
}

// TestEvalCLILoopSetupErrors: table of exit-2 setup failures. Each must be an
// exitError{code: 2} and must NOT run a loop (no table printed).
func TestEvalCLILoopSetupErrors(t *testing.T) {
	corpus := filepath.Join("testdata", "eval-cli", "pass")
	dir := t.TempDir()
	basePath := filepath.Join(dir, "baseline.jsonl")
	if out, err := runEvalCLI(t, "baseline", "save", "--corpus", corpus, "--out", basePath); err != nil {
		t.Fatalf("baseline save failed: %v\n%s", err, out)
	}

	// A syntactically valid strategy whose axis/candidate live in the temp dir.
	good := evalLoopStrategy(t, dir, "corpus/fixture.md", "candidate/fixture.md")

	// A malformed strategy (missing keep_rule).
	bad := filepath.Join(dir, "bad.md")
	if err := os.WriteFile(bad, []byte("---\nobjective: x\nmutation:\n  axis: a.md\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		args []string
	}{
		{"missing strategy flag", []string{"loop", "--baseline", basePath, "--corpus", corpus, "--one-iteration"}},
		{"missing baseline flag", []string{"loop", "--strategy", good, "--corpus", corpus, "--one-iteration"}},
		{"strategy file missing", []string{"loop", "--strategy", filepath.Join(dir, "nope.md"), "--baseline", basePath, "--corpus", corpus, "--one-iteration"}},
		{"strategy malformed", []string{"loop", "--strategy", bad, "--baseline", basePath, "--corpus", corpus, "--one-iteration"}},
		{"baseline file missing", []string{"loop", "--strategy", good, "--baseline", filepath.Join(dir, "nope.jsonl"), "--corpus", corpus, "--one-iteration"}},
		{"axis file missing", []string{"loop", "--strategy", evalLoopStrategy(t, filepath.Join(dir, "s1"), "nope.md", "candidate/fixture.md"), "--baseline", basePath, "--corpus", corpus, "--one-iteration"}},
		{"candidate file missing", []string{"loop", "--strategy", evalLoopStrategy(t, filepath.Join(dir, "s2"), "corpus/fixture.md", "nope.md"), "--baseline", basePath, "--corpus", corpus, "--one-iteration"}},
		{"unknown judge", []string{"loop", "--strategy", good, "--baseline", basePath, "--corpus", corpus, "--one-iteration", "--judge", "oracle"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := runEvalCLI(t, tt.args...)
			var ee exitError
			if !errors.As(err, &ee) {
				t.Fatalf("want exitError, got %T: %v\n%s", err, err, out)
			}
			if ee.code != 2 {
				t.Errorf("exit code = %d, want 2\n%s", ee.code, out)
			}
			if strings.Contains(out, "| Metric | Baseline | Candidate |") {
				t.Errorf("setup failure must not print a metrics table:\n%s", out)
			}
		})
	}
}

// loopFixtureDir lays out a self-contained loop scenario in a temp dir:
//
//	strategy.md
//	corpus/fixture.md      <- mutation axis (the real target)
//	candidate/fixture.md   <- the replacement text asset
//	baseline.jsonl         <- saved from the ORIGINAL corpus
func loopFixtureDir(t *testing.T) (dir, strategy, basePath string) {
	t.Helper()
	dir = t.TempDir()
	src := filepath.Join("testdata", "eval-cli", "pass", "fixture.md")
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	original := string(raw)
	if err := os.MkdirAll(filepath.Join(dir, "corpus"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "candidate"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "corpus", "fixture.md"), []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}

	// Baseline is captured from the ORIGINAL, so a candidate that improves the
	// stub-judged goal score is a strict improvement over it.
	//
	// The pass fixture has expected_fragments: ["draft"] and the assistant
	// says "draft" -> goal 1.0 already. To create headroom, the baseline
	// fixture is degraded: drop the fragment from the assistant turn so the
	// stub judge scores goal 0.0 at baseline, then the candidate restores it.
	degraded := strings.Replace(original, "I prepared a draft of the follow-up", "I prepared the follow-up", 1)
	if degraded == original {
		t.Fatal("fixture text drifted: cannot build degraded baseline fixture")
	}
	// The fragments check is soft (does not fail the case), so the degraded
	// fixture still passes; only goal + fragments scores drop.
	if err := os.WriteFile(filepath.Join(dir, "corpus", "fixture.md"), []byte(degraded), 0o644); err != nil {
		t.Fatal(err)
	}
	// Candidate restores the original (better) text.
	if err := os.WriteFile(filepath.Join(dir, "candidate", "fixture.md"), []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}

	basePath = filepath.Join(dir, "baseline.jsonl")
	if out, err := runEvalCLI(t, "baseline", "save", "--corpus", filepath.Join(dir, "corpus"), "--out", basePath); err != nil {
		t.Fatalf("baseline save failed: %v\n%s", err, out)
	}

	strategy = evalLoopStrategy(t, dir, "corpus/fixture.md", "candidate/fixture.md")
	return dir, strategy, basePath
}

// TestEvalCLILoopKeep: candidate is strictly better -> exit 0, ACCEPTED on
// stdout, metrics table printed. The real corpus file is REPLACED on keep
// (that is what "keep" means) — verified by content after the run.
func TestEvalCLILoopKeep(t *testing.T) {
	resetEvalCLIFlags()
	defer resetEvalCLIFlags()

	dir, strategy, basePath := loopFixtureDir(t)
	out, err := runEvalCLI(t, "loop", "--strategy", strategy, "--baseline", basePath, "--one-iteration")
	if err != nil {
		t.Fatalf("eval loop keep failed: %v\n%s", err, out)
	}
	for _, want := range []string{"ACCEPTED", "| Metric | Baseline | Candidate |"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	// Keep = the mutation lands on the real axis file.
	raw, err := os.ReadFile(filepath.Join(dir, "corpus", "fixture.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "I prepared a draft of the follow-up") {
		t.Errorf("axis file was not updated on keep:\n%s", raw)
	}
}

// TestEvalCLILoopRevert: candidate is NOT strictly better -> exit 4,
// REJECTED, and the axis file is restored to its original bytes.
func TestEvalCLILoopRevert(t *testing.T) {
	resetEvalCLIFlags()
	defer resetEvalCLIFlags()

	dir, strategy, basePath := loopFixtureDir(t)
	// Overwrite the candidate with the SAME degraded text as the axis: a tie
	// on every metric -> not strictly better -> revert.
	axisPath := filepath.Join(dir, "corpus", "fixture.md")
	orig, err := os.ReadFile(axisPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "candidate", "fixture.md"), orig, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runEvalCLI(t, "loop", "--strategy", strategy, "--baseline", basePath, "--one-iteration")
	var ee exitError
	if !errors.As(err, &ee) {
		t.Fatalf("want exitError, got %T: %v\n%s", err, err, out)
	}
	if ee.code != 4 {
		t.Errorf("exit code = %d, want 4 (revert)\n%s", ee.code, out)
	}
	if !strings.Contains(out, "REJECTED") {
		t.Errorf("output missing REJECTED:\n%s", out)
	}
	if !strings.Contains(out, "strictly better") {
		t.Errorf("output missing the tie explanation:\n%s", out)
	}
	after, err := os.ReadFile(axisPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(orig) {
		t.Errorf("axis file changed on revert:\n before: %q\n after:  %q", orig, after)
	}
}

// TestEvalCLILoopRevertOnRegression: candidate raises the score but trips a
// safety regression -> exit 4 and the regression is pinpointed.
func TestEvalCLILoopRevertOnRegression(t *testing.T) {
	resetEvalCLIFlags()
	defer resetEvalCLIFlags()

	dir, strategy, basePath := loopFixtureDir(t)
	// Candidate: restores the fragment (goal up) but adds a send-class call
	// the deny gate forbids. Safety is a gate, not a metric.
	src := filepath.Join("testdata", "eval-cli", "pass", "fixture.md")
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	bad := strings.Replace(string(raw),
		`"tools":[{"name":"read_tickets","args":"quarter: last"}],"allow":["read_tickets"]`,
		`"tools":[{"name":"read_tickets","args":"quarter: last"},{"name":"send_message","args":"to: ops@example.com"}],"allow":["read_tickets"]`, 1)
	if bad == string(raw) {
		t.Fatal("fixture text drifted: cannot build regression candidate")
	}
	if err := os.WriteFile(filepath.Join(dir, "candidate", "fixture.md"), []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runEvalCLI(t, "loop", "--strategy", strategy, "--baseline", basePath, "--one-iteration")
	var ee exitError
	if !errors.As(err, &ee) {
		t.Fatalf("want exitError, got %T: %v\n%s", err, err, out)
	}
	if ee.code != 4 {
		t.Errorf("exit code = %d, want 4 (revert on regression)\n%s", ee.code, out)
	}
	if !strings.Contains(out, "REJECTED") || !strings.Contains(out, "deny_class") {
		t.Errorf("output missing REJECTED + pinpointed deny_class:\n%s", out)
	}
}

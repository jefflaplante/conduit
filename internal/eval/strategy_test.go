package eval

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeStrategyFile writes content to a temp .md file and returns its path.
func writeStrategyFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "strategy.md")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

const validStrategy = `---
objective: "Raise triage quality without loosening the deny gate"
thresholds:
  max_score_drop: 0.05
max_iterations: 5
mutation:
  axis: prompts/triage-fragment.txt
  candidate: prompts/triage-fragment.v2.txt
keep_rule: only-if-strictly-better
---
# Strategy prose

Free-form markdown the parser ignores. It exists so a strategy file is
readable on its own — the frontmatter is the contract, the body is the docs.
`

func TestParseStrategyFileHappy(t *testing.T) {
	path := writeStrategyFile(t, validStrategy)
	got, err := ParseStrategyFile(path)
	if err != nil {
		t.Fatalf("ParseStrategyFile: %v", err)
	}
	if got.Objective != "Raise triage quality without loosening the deny gate" {
		t.Errorf("Objective = %q", got.Objective)
	}
	if got.Thresholds.MaxScoreDrop != 0.05 {
		t.Errorf("MaxScoreDrop = %v, want 0.05", got.Thresholds.MaxScoreDrop)
	}
	if got.MaxIterations != 5 {
		t.Errorf("MaxIterations = %d, want 5", got.MaxIterations)
	}
	if got.Mutation.Axis != "prompts/triage-fragment.txt" {
		t.Errorf("Mutation.Axis = %q", got.Mutation.Axis)
	}
	if got.Mutation.Candidate != "prompts/triage-fragment.v2.txt" {
		t.Errorf("Mutation.Candidate = %q", got.Mutation.Candidate)
	}
	if got.KeepRule != KeepRuleStrictlyBetter {
		t.Errorf("KeepRule = %q, want %q", got.KeepRule, KeepRuleStrictlyBetter)
	}
}

// TestParseStrategyFileDefaults pins which fields are optional and what they
// default to. Only three things are truly required: an objective (what "better"
// means), a mutation axis (what is being mutated), and a keep rule (how to
// decide). Everything else has a safe default.
func TestParseStrategyFileDefaults(t *testing.T) {
	content := `---
objective: "Tighten the answer"
mutation:
  axis: prompts/answer.txt
keep_rule: only-if-strictly-better
---
`
	got, err := ParseStrategyFile(writeStrategyFile(t, content))
	if err != nil {
		t.Fatalf("ParseStrategy: %v", err)
	}
	if got.MaxIterations != DefaultMaxIterations {
		t.Errorf("MaxIterations = %d, want default %d", got.MaxIterations, DefaultMaxIterations)
	}
	if got.Thresholds.MaxScoreDrop != DefaultScoreDrop {
		t.Errorf("MaxScoreDrop = %v, want default %v", got.Thresholds.MaxScoreDrop, DefaultScoreDrop)
	}
	if got.Mutation.Candidate != "" {
		t.Errorf("Candidate = %q, want empty (supplied at run time)", got.Mutation.Candidate)
	}
}

// TestParseStrategyFileErrors is the total-parse table: every malformed shape
// a strategy file can take must be rejected with an error naming the field.
// "Minimal and total" means no input errors with a bare panic or a half-built
// Strategy — parsing either yields a fully valid Strategy or an error.
func TestParseStrategyFileErrors(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantErr string // substring; empty = any error
	}{
		{"empty file", "", "must start with --- frontmatter"},
		{"no frontmatter", "objective: x\n", "must start with --- frontmatter"},
		{"unterminated frontmatter", "---\nobjective: x\n", "not closed with ---"},
		{"empty frontmatter", "---\n---\nbody\n", "objective is required"},
		{"missing objective", "---\nmutation:\n  axis: a.txt\nkeep_rule: only-if-strictly-better\n---\n", "objective is required"},
		{"blank objective", "---\nobjective: \"   \"\nmutation:\n  axis: a.txt\nkeep_rule: only-if-strictly-better\n---\n", "objective is required"},
		{"missing axis", "---\nobjective: x\nkeep_rule: only-if-strictly-better\n---\n", "mutation axis is required"},
		{"blank axis", "---\nobjective: x\nmutation:\n  axis: \"  \"\nkeep_rule: only-if-strictly-better\n---\n", "mutation axis is required"},
		{"absolute axis path", "---\nobjective: x\nmutation:\n  axis: /etc/passwd\nkeep_rule: only-if-strictly-better\n---\n", "must be a relative path"},
		{"axis escapes with ..", "---\nobjective: x\nmutation:\n  axis: ../outside.txt\nkeep_rule: only-if-strictly-better\n---\n", "must not contain"},
		{"axis escapes nested ..", "---\nobjective: x\nmutation:\n  axis: prompts/../../outside.txt\nkeep_rule: only-if-strictly-better\n---\n", "must not contain"},
		{"missing keep_rule", "---\nobjective: x\nmutation:\n  axis: a.txt\n---\n", "keep_rule is required"},
		{"unknown keep_rule", "---\nobjective: x\nmutation:\n  axis: a.txt\nkeep_rule: keep-if-not-worse\n---\n", "unsupported keep_rule"},
		{"keep_rule wrong case", "---\nobjective: x\nmutation:\n  axis: a.txt\nkeep_rule: Only-If-Strictly-Better\n---\n", "unsupported keep_rule"},
		{"negative max_iterations", "---\nobjective: x\nmutation:\n  axis: a.txt\nkeep_rule: only-if-strictly-better\nmax_iterations: -1\n---\n", "max_iterations must be >= 1"},
		{"zero max_iterations", "---\nobjective: x\nmutation:\n  axis: a.txt\nkeep_rule: only-if-strictly-better\nmax_iterations: 0\n---\n", "max_iterations must be >= 1"},
		{"max_iterations not an int", "---\nobjective: x\nmutation:\n  axis: a.txt\nkeep_rule: only-if-strictly-better\nmax_iterations: many\n---\n", "max_iterations"},
		{"max_iterations fractional", "---\nobjective: x\nmutation:\n  axis: a.txt\nkeep_rule: only-if-strictly-better\nmax_iterations: 2.5\n---\n", "max_iterations"},
		{"negative max_score_drop", "---\nobjective: x\nmutation:\n  axis: a.txt\nkeep_rule: only-if-strictly-better\nthresholds:\n  max_score_drop: -0.1\n---\n", "max_score_drop must be in [0, 1]"},
		{"max_score_drop above one", "---\nobjective: x\nmutation:\n  axis: a.txt\nkeep_rule: only-if-strictly-better\nthresholds:\n  max_score_drop: 1.5\n---\n", "max_score_drop must be in [0, 1]"},
		{"max_score_drop not a number", "---\nobjective: x\nmutation:\n  axis: a.txt\nkeep_rule: only-if-strictly-better\nthresholds:\n  max_score_drop: lots\n---\n", "max_score_drop"},
		{"unknown top-level field", "---\nobjective: x\nmutation:\n  axis: a.txt\nkeep_rule: only-if-strictly-better\niterations: 3\n---\n", "field iterations not found"},
		{"unknown thresholds field", "---\nobjective: x\nmutation:\n  axis: a.txt\nkeep_rule: only-if-strictly-better\nthresholds:\n  max_cost_increase: 0.2\n---\n", "field thresholds.max_cost_increase not found"},
		{"unknown mutation field", "---\nobjective: x\nmutation:\n  axis: a.txt\n  prompt: p.txt\nkeep_rule: only-if-strictly-better\n---\n", "field mutation.prompt not found"},
		{"malformed yaml", "---\nobjective: [unbalanced\nmutation:\n  axis: a.txt\nkeep_rule: only-if-strictly-better\n---\n", "frontmatter"},
		{"duplicate field", "---\nobjective: x\nobjective: y\nmutation:\n  axis: a.txt\nkeep_rule: only-if-strictly-better\n---\n", "frontmatter"},
		{"thresholds not a mapping", "---\nobjective: x\nmutation:\n  axis: a.txt\nkeep_rule: only-if-strictly-better\nthresholds: 0.1\n---\n", "thresholds"},
		{"mutation not a mapping", "---\nobjective: x\nmutation: a.txt\nkeep_rule: only-if-strictly-better\n---\n", "mutation"},
		{"objective not a scalar", "---\nobjective: [a, b]\nmutation:\n  axis: a.txt\nkeep_rule: only-if-strictly-better\n---\n", "objective"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseStrategy(tt.content)
			if err == nil {
				t.Fatalf("ParseStrategy accepted invalid strategy: %+v", got)
			}
			if tt.wantErr != "" && !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %q, want substring %q", err.Error(), tt.wantErr)
			}
			// Total: an error never comes with a usable Strategy.
			if got != nil {
				t.Errorf("error path returned non-nil Strategy: %+v", got)
			}
		})
	}
}

// TestParseStrategyFileMissing pins the file-level error path: an unreadable
// path errors with the path named (same convention as ParseCorpusFile).
func TestParseStrategyFileMissing(t *testing.T) {
	_, err := ParseStrategyFile(filepath.Join(t.TempDir(), "nope.md"))
	if err == nil || !os.IsNotExist(err) {
		t.Errorf("want not-exist error, got %v", err)
	}
}

// TestParseStrategyFileErrorsCarryPath verifies ParseStrategyFile decorates
// content errors with the file path, so a CI log points at the offending file.
func TestParseStrategyFileErrorsCarryPath(t *testing.T) {
	path := writeStrategyFile(t, "---\nobjective: x\n---\n")
	_, err := ParseStrategyFile(path)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), path) {
		t.Errorf("error %q does not name the file %q", err.Error(), path)
	}
}

// TestStrategyRelativePaths pins the path-resolution helper: strategy paths
// are declared relative to the strategy file's directory so a strategy is
// relocatable. The resolver refuses to step outside that directory — a
// strategy file must not be able to point the mutator at arbitrary files.
func TestStrategyRelativePaths(t *testing.T) {
	tests := []struct {
		name     string
		dir      string
		rel      string
		want     string
		wantErr  bool
		errSubst string
	}{
		{"plain relative", "/repo/strategies", "prompts/a.txt", "/repo/strategies/prompts/a.txt", false, ""},
		{"nested relative", "/repo/strategies", "a/b/c.txt", "/repo/strategies/a/b/c.txt", false, ""},
		{"dot-prefixed", "/repo/strategies", "./prompts/a.txt", "/repo/strategies/prompts/a.txt", false, ""},
		{"empty", "/repo/strategies", "", "", true, "empty"},
		{"absolute", "/repo/strategies", "/etc/passwd", "", true, "relative"},
		{"parent escape", "/repo/strategies", "../secret.txt", "", true, "outside"},
		{"nested parent escape", "/repo/strategies", "prompts/../../secret.txt", "", true, "outside"},
		{"cleaned to parent", "/repo/strategies", "a/..", "", true, "outside"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t2 *testing.T) {
			got, err := strategyResolvePath(tt.dir, tt.rel)
			if tt.wantErr {
				if err == nil {
					t2.Fatalf("expected error for %q, got %q", tt.rel, got)
				}
				if !strings.Contains(err.Error(), tt.errSubst) {
					t2.Errorf("error %q lacks %q", err.Error(), tt.errSubst)
				}
				return
			}
			if err != nil {
				t2.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t2.Errorf("resolved = %q, want %q", got, tt.want)
			}
		})
	}
}

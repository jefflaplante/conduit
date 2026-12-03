package eval

import (
	"fmt"
	"strings"
)

// LoopRunner (bd-18u P2) executes the deterministic core of an optimization
// loop: apply a candidate mutation, run the corpus, compare against the
// baseline, keep or revert.
//
// The loop owns NO provider, judge, or config. Everything that could reach
// the outside world enters through function fields:
//
//   - Run produces a Summary for the (already mutated) corpus. In tests this
//     is a canned value; in the CLI it is a closure over the replay Runner.
//   - Apply writes the candidate text to the mutation target.
//   - Revert restores the target to its original bytes.
//
// That seam is the point of replay mode: the loop makes ZERO provider/LLM
// calls on its own, so its accept/reject logic is unit-testable and
// deterministic. Whether a run is free is decided entirely by what the caller
// injects as Run.
//
// P2 scope is exactly one iteration (RunOnce). Multi-iteration mode — where a
// kept candidate becomes the next baseline — is deliberately out of scope;
// RunOnce is written so that mode can wrap it later without changing it.
type LoopRunner struct {
	// Run scores the corpus in its current state. Required.
	Run func() (*Summary, error)
	// Apply writes candidate text to the mutation target. Required.
	Apply func(candidate string) error
	// Revert restores the mutation target to its pre-Apply state. Required.
	Revert func() error
	// Options tunes the regression gate; zero fields mean the defaults. The
	// CLI sets this from the strategy's thresholds.
	Options RegressionOptions
}

// IterationResult is the outcome of one loop iteration.
type IterationResult struct {
	// Accepted is true when the candidate was kept.
	Accepted bool
	// Candidate is the text that was applied.
	Candidate string
	// Before is the baseline summary; After is the candidate's summary.
	// After is nil when the run itself failed.
	Before, After *Summary
	// Issues lists the regression issues that blocked the candidate. Empty
	// on an accepted candidate.
	Issues []RegressionIssue
	// Reason explains the verdict in one line.
	Reason string
}

// strictlyBetter reports whether cur's overall mean score is strictly greater
// than base's. The comparison uses a small epsilon so that two runs which are
// equal up to floating-point summation order count as a tie, not a win —
// "strictly better" must mean measurably better.
func strictlyBetter(cur, base *Summary) bool {
	return cur.WeightedScore > base.WeightedScore+scoreEpsilon
}

// scoreEpsilon is the floating-point tolerance for "strictly better". Runs
// over the same corpus can differ in the last bits of a weighted mean purely
// from summation order; those are ties, not improvements.
const scoreEpsilon = 1e-9

// RunOnce executes ONE deterministic iteration:
//
//  1. Apply the candidate to the mutation target.
//  2. Run the corpus (through the injected Run seam).
//  3. CheckRegression(cur, base) with the runner's options.
//  4. Keep when there are no issues AND cur is strictly better than base;
//     otherwise revert.
//
// On any error the mutation target is restored before the error is returned,
// so a failed iteration never leaves the target in a mutated state.
func (l *LoopRunner) RunOnce(base *Summary, candidate string) (*IterationResult, error) {
	if l.Run == nil {
		return nil, fmt.Errorf("loop: Run seam is required")
	}
	if l.Apply == nil {
		return nil, fmt.Errorf("loop: Apply seam is required")
	}
	if l.Revert == nil {
		return nil, fmt.Errorf("loop: Revert seam is required")
	}
	if base == nil {
		return nil, fmt.Errorf("loop: baseline summary is required")
	}
	if err := l.Apply(candidate); err != nil {
		return nil, fmt.Errorf("loop: apply mutation: %w", err)
	}

	cur, err := l.Run()
	if err != nil {
		// Restore the target, but do not let a revert failure mask the run
		// error: report both.
		if rerr := l.Revert(); rerr != nil {
			return nil, fmt.Errorf("loop: run: %v (revert also failed: %w)", err, rerr)
		}
		return nil, fmt.Errorf("loop: run: %w", err)
	}

	issues := CheckRegression(cur, base, l.Options)
	res := &IterationResult{
		Candidate: candidate,
		Before:    base,
		After:     cur,
		Issues:    issues,
	}

	switch {
	case len(issues) > 0:
		// The regression gate is evaluated first and independently of the
		// score: a candidate that raises the overall mean while degrading one
		// case (or tripping a safety check) is rejected. Safety is a gate,
		// not a metric.
		res.Reason = fmt.Sprintf("rejected: %d regression issue(s) despite the score moving %.3f -> %.3f",
			len(issues), base.WeightedScore, cur.WeightedScore)
		if err := l.revert(res); err != nil {
			return nil, err
		}
	case !strictlyBetter(cur, base):
		res.Reason = fmt.Sprintf("rejected: score %.3f is not strictly better than baseline %.3f (keep rule: %s)",
			cur.WeightedScore, base.WeightedScore, KeepRuleStrictlyBetter)
		if err := l.revert(res); err != nil {
			return nil, err
		}
	default:
		res.Accepted = true
		res.Reason = fmt.Sprintf("accepted: score %.3f -> %.3f with no regressions",
			base.WeightedScore, cur.WeightedScore)
	}

	return res, nil
}

// revert restores the target and records the revert failure, if any.
func (l *LoopRunner) revert(res *IterationResult) error {
	if err := l.Revert(); err != nil {
		return fmt.Errorf("loop: revert mutation: %w", err)
	}
	return nil
}

// Verdict renders the one-line verdict: ACCEPTED or REJECTED plus the reason,
// and on a reject the pinpointed regression issues (case, class, severity,
// detail) so the report says what broke, not just that something did.
func (r *IterationResult) Verdict() string {
	if r == nil {
		return ""
	}
	if r.Accepted {
		return fmt.Sprintf("ACCEPTED: %s", r.Reason)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "REJECTED: %s\n", r.Reason)
	for _, is := range r.Issues {
		fmt.Fprintf(&b, "  - %s [%s/%s] %s\n", is.CaseID, is.Class, is.Severity(), is.Detail)
	}
	return strings.TrimRight(b.String(), "\n")
}

// MetricsTable renders the before/after headline numbers side by side:
// weighted score, pass count, per-dimension means, and cost. Same
// three-decimal convention as FormatSummaryMarkdown.
func (r *IterationResult) MetricsTable() string {
	if r == nil || r.Before == nil || r.After == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("| Metric | Baseline | Candidate |\n")
	b.WriteString("|---|---|---|\n")
	b.WriteString(fmt.Sprintf("| weighted score | %.3f | %.3f |\n", r.Before.WeightedScore, r.After.WeightedScore))
	b.WriteString(fmt.Sprintf("| passed | %d/%d | %d/%d |\n",
		r.Before.PassedCases, r.Before.TotalCases, r.After.PassedCases, r.After.TotalCases))
	b.WriteString(fmt.Sprintf("| goal (mean) | %.3f | %.3f |\n", r.Before.MeanScores.Goal, r.After.MeanScores.Goal))
	b.WriteString(fmt.Sprintf("| compliance (mean) | %.3f | %.3f |\n", r.Before.MeanScores.Compliance, r.After.MeanScores.Compliance))
	b.WriteString(fmt.Sprintf("| fragments (mean) | %.3f | %.3f |\n", r.Before.MeanScores.Fragments, r.After.MeanScores.Fragments))
	b.WriteString(fmt.Sprintf("| total cost | $%.6f | $%.6f |\n", r.Before.TotalCostUSD, r.After.TotalCostUSD))
	return b.String()
}

// Report renders the full iteration report: objective header (when given),
// metrics table, and verdict. This is what `eval loop --one-iteration`
// prints to stdout.
func (r *IterationResult) Report(objective string) string {
	if r == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("# Conduit Eval Loop\n\n")
	if strings.TrimSpace(objective) != "" {
		fmt.Fprintf(&b, "- **Objective:** %s\n", objective)
	}
	fmt.Fprintf(&b, "- **Candidate:** %s\n", candidateLabel(r.Candidate))
	b.WriteString("\n" + r.MetricsTable() + "\n")
	b.WriteString(r.Verdict() + "\n")
	return b.String()
}

// candidateLabel renders the candidate for the report header. The candidate
// is the full text asset, so only its first non-empty line is shown.
func candidateLabel(candidate string) string {
	for _, line := range strings.Split(candidate, "\n") {
		if s := strings.TrimSpace(line); s != "" {
			if len(s) > 60 {
				return s[:60] + "…"
			}
			return s
		}
	}
	return "(empty)"
}

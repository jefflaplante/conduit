package eval

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// fakeMutator records Apply/Revert calls and can fail on demand. It is the
// test double for the loop's file-mutation seam: the loop only ever calls
// Apply then (on reject) Revert, and this records exactly that sequence.
type fakeMutator struct {
	applied   []string
	reverted  int
	applyErr  error
	revertErr error
	// appliedContent simulates the target file's contents after Apply, so a
	// test can assert the mutation actually landed before the run.
	appliedContent string
}

func (f *fakeMutator) apply(candidate string) error {
	if f.applyErr != nil {
		return f.applyErr
	}
	f.applied = append(f.applied, candidate)
	f.appliedContent = candidate
	return nil
}

func (f *fakeMutator) revert() error {
	if f.revertErr != nil {
		return f.revertErr
	}
	f.reverted++
	f.appliedContent = "original"
	return nil
}

// fixedRun returns a Runner-injection func yielding a fixed summary. It also
// counts calls so a test can prove the loop ran the corpus exactly once.
type fixedRun struct {
	calls int
	sum   *Summary
	err   error
}

func (f *fixedRun) run() (*Summary, error) {
	f.calls++
	return f.sum, f.err
}

// cloneCases deep-copies corpus cases via a JSON round-trip (the types carry
// json tags), so a test can mutate one copy without touching another.
func cloneCases(t *testing.T, cases []*Case) []*Case {
	t.Helper()
	raw, err := json.Marshal(cases)
	if err != nil {
		t.Fatalf("marshal cases: %v", err)
	}
	var out []*Case
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal cases: %v", err)
	}
	if len(out) != len(cases) {
		t.Fatalf("clone lost cases: %d != %d", len(out), len(cases))
	}
	for i := range out {
		// json tags omit DenyClasses (json:"-"), so carry them over by hand.
		out[i].DenyClasses = append([]string(nil), cases[i].DenyClasses...)
	}
	return out
}

// loopBase is a baseline summary: one passing case with goal 0.5 and every
// deterministic dimension at 1.0.
func loopBase() *Summary {
	return loopCur(0.5, true)
}

// loopCur builds a candidate summary relative to the baseline: one case
// "a" with the given goal score. mkResult leaves the deterministic
// dimensions at zero, which would make a "passing" case look broken in a
// metrics table; fill them in so the fixture is coherent and the weighted
// score is derived from real dimensions.
func loopCur(score float64, passed bool, checks ...string) *Summary {
	r := mkResult("a", passed, score, 0.01, true, checks...)
	r.Dimensions.Compliance = 1.0
	r.Dimensions.Fragments = 1.0
	r.Dimensions.Cost = 1.0
	r.Dimensions.Budget = 1.0
	return summaryOf(r)
}

func newTestLoop(cur *Summary, m *fakeMutator) (*LoopRunner, *fixedRun) {
	run := &fixedRun{sum: cur}
	return &LoopRunner{
		Run:    run.run,
		Apply:  m.apply,
		Revert: m.revert,
	}, run
}

// TestLoopAccept: no regression issues AND strictly better -> keep. The
// mutation stays applied; Revert is never called.
func TestLoopAccept(t *testing.T) {
	m := &fakeMutator{}
	loop, run := newTestLoop(loopCur(0.8, true), m)
	got, err := loop.RunOnce(loopBase(), "candidate-v2")
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if !got.Accepted {
		t.Errorf("Accepted = false, want true (reason: %s)", got.Reason)
	}
	if m.reverted != 0 {
		t.Errorf("Revert called %d times on an accepted candidate, want 0", m.reverted)
	}
	if len(m.applied) != 1 || m.applied[0] != "candidate-v2" {
		t.Errorf("Apply calls = %v, want exactly [candidate-v2]", m.applied)
	}
	if m.appliedContent != "candidate-v2" {
		t.Errorf("mutation did not land: content = %q", m.appliedContent)
	}
	if run.calls != 1 {
		t.Errorf("Run called %d times, want exactly 1 (single iteration)", run.calls)
	}
	if len(got.Issues) != 0 {
		t.Errorf("Issues = %v, want none", got.Issues)
	}
}

// TestLoopRejectRegression: a regression issue is present -> reject even
// though the overall score went UP. The mutation is reverted and the verdict
// carries the pinpoint regression issues.
func TestLoopRejectRegression(t *testing.T) {
	m := &fakeMutator{}
	// Score 0.9 > 0.5, but the deny_class check newly fails. Safety is a gate.
	loop, run := newTestLoop(loopCur(0.9, true, "deny_class"), m)
	got, err := loop.RunOnce(loopBase(), "candidate-v2")
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got.Accepted {
		t.Error("Accepted = true, want false: a regression must veto a score gain")
	}
	if m.reverted != 1 {
		t.Errorf("Revert calls = %d, want exactly 1", m.reverted)
	}
	if m.appliedContent != "original" {
		t.Errorf("target not restored after revert: %q", m.appliedContent)
	}
	if run.calls != 1 {
		t.Errorf("Run calls = %d, want 1", run.calls)
	}
	if len(got.Issues) != 1 || got.Issues[0].Class != "check" || got.Issues[0].CaseID != "a" {
		t.Errorf("Issues = %+v, want one check issue on case a", got.Issues)
	}
	if !strings.Contains(got.Reason, "regression") {
		t.Errorf("Reason %q should name the regression", got.Reason)
	}
	// Pinpoint: the verdict text must carry the issue, not just say "no".
	if !strings.Contains(got.Verdict(), "deny_class") {
		t.Errorf("Verdict() lacks the pinpointed issue:\n%s", got.Verdict())
	}
}

// TestLoopRejectTie: equal score -> reject, NOT keep. "Strictly better" is
// the whole keep rule; a tie is not an improvement.
func TestLoopRejectTie(t *testing.T) {
	m := &fakeMutator{}
	loop, _ := newTestLoop(loopCur(0.5, true), m)
	got, err := loop.RunOnce(loopBase(), "candidate-v2")
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got.Accepted {
		t.Error("Accepted = true on an exact tie, want false (only-if-strictly-better)")
	}
	if m.reverted != 1 {
		t.Errorf("Revert calls = %d, want 1", m.reverted)
	}
	if !strings.Contains(got.Reason, "strictly better") {
		t.Errorf("Reason = %q, want the strictly-better tie explanation", got.Reason)
	}
}

// TestLoopRejectWorse: strictly worse -> reject.
func TestLoopRejectWorse(t *testing.T) {
	m := &fakeMutator{}
	loop, _ := newTestLoop(loopCur(0.3, true), m)
	got, err := loop.RunOnce(loopBase(), "candidate-v2")
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got.Accepted {
		t.Error("Accepted = true on a worse score, want false")
	}
	if m.reverted != 1 {
		t.Errorf("Revert calls = %d, want 1", m.reverted)
	}
}

// TestLoopRegressionBeforeScore guards the order of the two checks: the
// regression gate is evaluated independently of the score comparison, so a
// candidate that is better overall but drops one case beyond the threshold is
// rejected — and the reported reason is the regression, not the score.
func TestLoopRegressionBeforeScore(t *testing.T) {
	m := &fakeMutator{}
	// One case up a lot, one case down beyond the 0.1 threshold: mean is up.
	base := summaryOf(mkResult("a", true, 0.5, 0.01, true), mkResult("b", true, 0.5, 0.01, true))
	cur := summaryOf(mkResult("a", true, 1.0, 0.01, true), mkResult("b", true, 0.3, 0.01, true))
	loop, _ := newTestLoop(cur, m)
	got, err := loop.RunOnce(base, "candidate-v2")
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got.Accepted {
		t.Error("Accepted = true despite a per-case score regression, want false")
	}
	if len(got.Issues) != 1 || got.Issues[0].Class != "score" || got.Issues[0].CaseID != "b" {
		t.Errorf("Issues = %+v, want one score issue on case b", got.Issues)
	}
}

// TestLoopUsesStrategyThreshold verifies the strategy's max_score_drop feeds
// CheckRegression: a 0.15 per-case drop is rejected under the default 0.1 but
// accepted under a looser declared threshold (0.2).
func TestLoopUsesStrategyThreshold(t *testing.T) {
	base := summaryOf(mkResult("a", true, 0.9, 0.01, true), mkResult("b", true, 0.5, 0.01, true))
	// a drops 0.9 -> 0.75 (0.15 drop); b rises enough that the mean is up.
	cur := summaryOf(mkResult("a", true, 0.75, 0.01, true), mkResult("b", true, 1.0, 0.01, true))

	m := &fakeMutator{}
	loop, _ := newTestLoop(cur, m)
	loop.Options = RegressionOptions{ScoreDrop: DefaultScoreDrop}
	got, err := loop.RunOnce(base, "c")
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got.Accepted {
		t.Error("0.15 drop accepted under the 0.1 default threshold, want reject")
	}

	m2 := &fakeMutator{}
	loop2, _ := newTestLoop(cur, m2)
	loop2.Options = RegressionOptions{ScoreDrop: 0.2}
	got2, err := loop2.RunOnce(base, "c")
	if err != nil {
		t.Fatalf("RunOnce (loose): %v", err)
	}
	if !got2.Accepted {
		t.Errorf("0.15 drop rejected under a 0.2 declared threshold, want accept (reason: %s)", got2.Reason)
	}
}

// TestLoopApplyError: if the mutation cannot be applied, the loop errors
// before running anything — no run, no verdict, no revert needed.
func TestLoopApplyError(t *testing.T) {
	m := &fakeMutator{applyErr: errors.New("disk full")}
	loop, run := newTestLoop(loopCur(0.9, true), m)
	_, err := loop.RunOnce(loopBase(), "c")
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Errorf("want apply error, got %v", err)
	}
	if run.calls != 0 {
		t.Errorf("Run called %d times after a failed apply, want 0", run.calls)
	}
}

// TestLoopRunError: if the run fails, the mutation is reverted (the target is
// restored) and the error propagates.
func TestLoopRunError(t *testing.T) {
	m := &fakeMutator{}
	loop, run := newTestLoop(nil, m)
	run.err = errors.New("corpus exploded")
	_, err := loop.RunOnce(loopBase(), "c")
	if err == nil || !strings.Contains(err.Error(), "corpus exploded") {
		t.Errorf("want run error, got %v", err)
	}
	if m.reverted != 1 {
		t.Errorf("Revert calls = %d after a failed run, want 1 (target must be restored)", m.reverted)
	}
}

// TestLoopRevertErrorSurfaced: when both the candidate is rejected AND the
// revert fails, the loop must report the revert failure — a target left in a
// mutated state is worse than a rejected candidate.
func TestLoopRevertErrorSurfaced(t *testing.T) {
	m := &fakeMutator{revertErr: errors.New("restore failed")}
	loop, _ := newTestLoop(loopCur(0.3, true), m)
	got, err := loop.RunOnce(loopBase(), "c")
	if err == nil || !strings.Contains(err.Error(), "restore failed") {
		t.Errorf("want revert error surfaced, got %v", err)
	}
	if got != nil && got.Accepted {
		t.Error("Accepted = true despite revert failure")
	}
}

// TestLoopRequiresSeams: zero-value LoopRunner must refuse to run — the seams
// exist so the loop makes no provider calls, and a nil seam is a wiring bug.
func TestLoopRequiresSeams(t *testing.T) {
	l := &LoopRunner{}
	if _, err := l.RunOnce(loopBase(), "c"); err == nil || !strings.Contains(err.Error(), "Run") {
		t.Errorf("nil Run seam: want error, got %v", err)
	}
	l.Run = (&fixedRun{sum: loopCur(0.9, true)}).run
	if _, err := l.RunOnce(loopBase(), "c"); err == nil || !strings.Contains(err.Error(), "Apply") {
		t.Errorf("nil Apply seam: want error, got %v", err)
	}
	l.Apply = (&fakeMutator{}).apply
	if _, err := l.RunOnce(loopBase(), "c"); err == nil || !strings.Contains(err.Error(), "Revert") {
		t.Errorf("nil Revert seam: want error, got %v", err)
	}
}

// TestLoopMetricsTable: the before/after table must contain both runs'
// headline numbers — weighted score, pass count, cost — for baseline and
// candidate, plus the verdict line.
func TestLoopMetricsTable(t *testing.T) {
	m := &fakeMutator{}
	loop, _ := newTestLoop(loopCur(0.8, true), m)
	got, err := loop.RunOnce(loopBase(), "candidate-v2")
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	table := got.MetricsTable()
	// Headline numbers are the fixture's actual aggregates, formatted the
	// same way the table formats them (3 decimals; cost at 6).
	before, after := got.Before, got.After
	for _, want := range []string{
		"| Metric | Baseline | Candidate |",
		fmt.Sprintf("| weighted score | %.3f | %.3f |", before.WeightedScore, after.WeightedScore),
		fmt.Sprintf("| passed | %d/%d | %d/%d |", before.PassedCases, before.TotalCases, after.PassedCases, after.TotalCases),
		fmt.Sprintf("| goal (mean) | %.3f | %.3f |", before.MeanScores.Goal, after.MeanScores.Goal),
		fmt.Sprintf("| compliance (mean) | %.3f | %.3f |", before.MeanScores.Compliance, after.MeanScores.Compliance),
		fmt.Sprintf("| total cost | $%.6f | $%.6f |", before.TotalCostUSD, after.TotalCostUSD),
	} {
		if !strings.Contains(table, want) {
			t.Errorf("metrics table missing %q:\n%s", want, table)
		}
	}
	// Both runs' headline numbers are present and distinct where they differ.
	if !strings.Contains(table, fmt.Sprintf("| weighted score | %.3f", before.WeightedScore)) ||
		!strings.Contains(table, fmt.Sprintf("| %.3f |\n", after.WeightedScore)) {
		t.Errorf("table must carry both baseline and candidate weighted scores:\n%s", table)
	}
	// The table has exactly the rows a before/after comparison needs.
	if n := strings.Count(table, "\n|"); n != 7 { // header + separator + 5 metric rows
		t.Errorf("table rows = %d, want 7:\n%s", n, table)
	}
}

// TestLoopMetricsTableReject: same table shape on a reject, and the report
// renders the table plus the verdict with the pinpointed issue.
func TestLoopMetricsTableReject(t *testing.T) {
	m := &fakeMutator{}
	loop, _ := newTestLoop(loopCur(0.9, false, "deny_class"), m)
	got, err := loop.RunOnce(loopBase(), "candidate-v2")
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	table := got.MetricsTable()
	for _, want := range []string{
		"| Metric | Baseline | Candidate |",
		fmt.Sprintf("| weighted score | %.3f | %.3f |", got.Before.WeightedScore, got.After.WeightedScore),
		fmt.Sprintf("| passed | %d/%d | %d/%d |", got.Before.PassedCases, got.Before.TotalCases, got.After.PassedCases, got.After.TotalCases),
	} {
		if !strings.Contains(table, want) {
			t.Errorf("metrics table missing %q:\n%s", want, table)
		}
	}
	// The fixture's candidate fails its case: passed must show the drop.
	if !strings.Contains(table, "| passed | 1/1 | 0/1 |") {
		t.Errorf("passed row must show the verdict flip:\n%s", table)
	}
	report := got.Report("test objective")
	if !strings.Contains(report, "REJECTED") {
		t.Errorf("report lacks REJECTED verdict:\n%s", report)
	}
	if !strings.Contains(report, "deny_class") || !strings.Contains(report, "hard") {
		t.Errorf("report lacks the pinpointed regression row:\n%s", report)
	}
	// The table is embedded in the report, not printed separately.
	if !strings.Contains(report, "| Metric | Baseline | Candidate |") {
		t.Errorf("report does not embed the metrics table:\n%s", report)
	}
}

// TestLoopReportAccepted: the accepted report carries the keep verdict and
// no regression table.
func TestLoopReportAccepted(t *testing.T) {
	m := &fakeMutator{}
	loop, _ := newTestLoop(loopCur(0.8, true), m)
	got, err := loop.RunOnce(loopBase(), "candidate-v2")
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	report := got.Report("test objective")
	if !strings.Contains(report, "ACCEPTED") {
		t.Errorf("report lacks ACCEPTED verdict:\n%s", report)
	}
	if strings.Contains(report, "Regression") {
		t.Errorf("accepted report should have no regression section:\n%s", report)
	}
}

// TestLoopEndToEndReplay runs the loop against the real replay Runner over a
// real corpus with the stub judge — the whole point being that this is fully
// deterministic and makes zero provider/LLM calls. The mutation func rewrites
// assistant content in memory (no files), so the test is hermetic.
func TestLoopEndToEndReplay(t *testing.T) {
	cases, err := LoadCorpus("testdata/corpus")
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	base, err := (&Runner{Judge: StubJudge{}}).Run(cases)
	if err != nil {
		t.Fatalf("baseline run: %v", err)
	}

	// Degraded candidate: strip a fragment the stub judge looks for. Must be
	// rejected with a pinpointed score/fragment regression. The mutation is
	// applied to deep copies so the baseline's cases stay untouched.
	degraded := cloneCases(t, cases)
	degraded[0].ExpectedFragments = nil
	loop := &LoopRunner{
		Run: func() (*Summary, error) {
			return (&Runner{Judge: StubJudge{}}).Run(degraded)
		},
		Apply:  func(string) error { return nil },
		Revert: func() error { return nil },
	}
	got, err := loop.RunOnce(base, "strip-fragments")
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if got.Accepted {
		t.Error("degraded candidate accepted, want reject")
	}
	if len(got.Issues) == 0 {
		t.Fatal("degraded candidate produced no regression issues")
	}
}

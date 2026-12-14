package tools

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"conduit/internal/logging"
	"conduit/internal/monitoring"
)

func TestToolCallOutcome(t *testing.T) {
	live := context.Background()
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	cases := []struct {
		name string
		ctx  context.Context
		r    *ExecutionResult
		want int
	}{
		{"success", live, &ExecutionResult{Result: &ToolResult{Success: true}}, monitoring.OutcomeOK},
		{"reported failure", live, &ExecutionResult{Result: &ToolResult{Success: false}}, monitoring.OutcomeError},
		{"error", live, &ExecutionResult{Error: errors.New("boom")}, monitoring.OutcomeError},
		{"cancelled error", live, &ExecutionResult{Error: context.Canceled}, monitoring.OutcomeCancelled},
		{"failure under a stopped turn", stopped, &ExecutionResult{Result: &ToolResult{Success: false}}, monitoring.OutcomeCancelled},
		{"success under a stopped turn", stopped, &ExecutionResult{Result: &ToolResult{Success: true}}, monitoring.OutcomeOK},
		{"nil", live, nil, monitoring.OutcomeError},
	}
	for _, c := range cases {
		if got := toolCallOutcome(c.ctx, c.r); got != c.want {
			t.Errorf("%s: outcome %s, want %s", c.name, monitoring.OutcomeLabel.Values[got], monitoring.OutcomeLabel.Values[c.want])
		}
	}
}

// A round is recorded once under its worst call, and its log line carries
// the turn's trace id.
func TestObserveToolRound_MetricAndLogLine(t *testing.T) {
	var buf bytes.Buffer
	prev := logging.Default()
	logging.SetDefault(logging.NewWithWriter("info", "json", &buf))
	defer logging.SetDefault(prev)

	p := monitoring.Perf()
	count := func(o int) uint64 { return p.ToolRoundDuration.At(o).Snapshot().Count }
	okBefore, errBefore := count(monitoring.OutcomeOK), count(monitoring.OutcomeError)

	ctx := logging.WithTraceID(context.Background(), "feedfacefeedfacefeedfacefeedface")
	good := &ExecutionResult{Result: &ToolResult{Success: true}}
	bad := &ExecutionResult{Error: errors.New("boom")}
	observeToolRound(ctx, 0, []*ExecutionResult{good, good}, nil, 30*time.Millisecond)
	observeToolRound(ctx, 1, []*ExecutionResult{good, bad}, nil, 40*time.Millisecond)

	if count(monitoring.OutcomeOK)-okBefore != 1 || count(monitoring.OutcomeError)-errBefore != 1 {
		t.Fatal("tool rounds were not recorded once under each outcome")
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("log lines = %q", lines)
	}
	for _, want := range []string{`"msg":"tool round"`, `"trace_id":"feedfacefeedfacefeedfacefeedface"`,
		`"depth":1`, `"calls":2`, `"failed":1`, `"outcome":"error"`, `"duration_ms":40`} {
		if !strings.Contains(lines[1], want) {
			t.Errorf("second line lacks %s: %s", want, lines[1])
		}
	}
}

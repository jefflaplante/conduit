package ai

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

// A provider call is recorded under how it ended, with the time to the
// first token when it streamed, and its log line carries the turn's trace
// id next to the provider and model the metric leaves out.
func TestObserveCall_MetricsAndLogLine(t *testing.T) {
	var buf bytes.Buffer
	prev := logging.Default()
	logging.SetDefault(logging.NewWithWriter("info", "json", &buf))
	defer logging.SetDefault(prev)

	p := monitoring.Perf()
	count := func(v *monitoring.HistogramVec, o int) uint64 { return v.At(o).Snapshot().Count }
	okBefore, errBefore, cancelBefore := count(p.ProviderCallDuration, monitoring.OutcomeOK),
		count(p.ProviderCallDuration, monitoring.OutcomeError), count(p.ProviderCallDuration, monitoring.OutcomeCancelled)
	ttftBefore := count(p.ProviderTTFT, monitoring.OutcomeOK)

	ctx := logging.WithTraceID(context.Background(), "0123456789abcdef0123456789abcdef")
	obs := &callObs{start: time.Now().Add(-200 * time.Millisecond), streaming: true}
	obs.firstDelta.Store(obs.start.Add(80 * time.Millisecond).UnixNano())
	observeCall(ctx, "acme", "acme-large", nil, 200, obs)
	observeCall(ctx, "acme", "acme-large", errors.New("boom"), 15, nil)
	observeCall(ctx, "acme", "acme-large", context.Canceled, 15, nil)

	if count(p.ProviderCallDuration, monitoring.OutcomeOK)-okBefore != 1 ||
		count(p.ProviderCallDuration, monitoring.OutcomeError)-errBefore != 1 ||
		count(p.ProviderCallDuration, monitoring.OutcomeCancelled)-cancelBefore != 1 {
		t.Fatal("provider calls were not recorded once under each outcome")
	}
	if got := count(p.ProviderTTFT, monitoring.OutcomeOK) - ttftBefore; got != 1 {
		t.Fatalf("ttft observations = %d, want 1 (the streamed call only)", got)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("log lines = %q", lines)
	}
	for _, want := range []string{`"msg":"provider call"`, `"trace_id":"0123456789abcdef0123456789abcdef"`,
		`"provider":"acme"`, `"model":"acme-large"`, `"outcome":"ok"`, `"latency_ms":200`, `"ttft_ms":80`} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("first line lacks %s: %s", want, lines[0])
		}
	}
	if !strings.Contains(lines[1], `"outcome":"error"`) || !strings.Contains(lines[2], `"outcome":"cancelled"`) {
		t.Fatalf("outcomes: %q", lines[1:])
	}
}

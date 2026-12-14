package ai

import (
	"context"
	"time"

	"conduit/internal/logging"
	"conduit/internal/monitoring"
)

// observeCall records one provider call in the performance metrics and
// writes the turn's log line for it (docs/performance.md). The metrics are
// labelled by outcome only: a model name is free text (a session can ask
// for any) and provider names are the operator's own, so neither is a
// label; both are in the log line here and in the call log, next to the
// turn's trace id.
func observeCall(ctx context.Context, providerName, model string, err error, latencyMs int64, obs *callObs) {
	outcome := monitoring.OutcomeOf(err)
	p := monitoring.Perf()
	p.ProviderCallDuration.At(outcome).ObserveDuration(time.Duration(latencyMs) * time.Millisecond)
	ttft := obs.ttftMs()
	if ttft != nil {
		p.ProviderTTFT.At(outcome).ObserveDuration(time.Duration(*ttft) * time.Millisecond)
	}

	args := []any{
		"provider", providerName,
		"model", model,
		"outcome", monitoring.OutcomeLabel.Values[outcome],
		"error_class", classifyCallError(err),
		"latency_ms", latencyMs,
	}
	if ctx != nil {
		if st, ok := ctx.Value(callStateKey{}).(*callState); ok {
			args = append(args, "phase", st.phase)
		}
	}
	if ttft != nil {
		args = append(args, "ttft_ms", *ttft)
	}
	if obs != nil && obs.queueWait > 0 {
		args = append(args, "queue_wait_ms", obs.queueWait.Milliseconds())
	}
	logging.FromContext(ctx).Info("provider call", args...)
}

// logRoute writes the turn's log line for the route the router chose
// (model "" is the provider's default).
func logRoute(ctx context.Context, providerName, model string, streaming bool) {
	logging.FromContext(ctx).Info("router route", "provider", providerName, "model", model, "streaming", streaming)
}

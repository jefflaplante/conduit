package tools

import (
	"context"
	"errors"
	"time"

	"conduit/internal/logging"
	"conduit/internal/monitoring"
)

// Performance metrics and the turn's log line for the tool loop
// (docs/performance.md). Labelled by outcome only: tool names are not a
// fixed set (skills and optional tools add to it), so they stay in the
// existing per-tool log lines.

// toolCallOutcome is how one tool call ended: cancelled when the turn was
// stopped under it, error when the tool failed or reported no success.
func toolCallOutcome(ctx context.Context, r *ExecutionResult) int {
	switch {
	case r == nil:
		return monitoring.OutcomeError
	case r.Error != nil || (r.Result != nil && !r.Result.Success):
		if errors.Is(ctx.Err(), context.Canceled) || errors.Is(r.Error, context.Canceled) {
			return monitoring.OutcomeCancelled
		}
		return monitoring.OutcomeError
	}
	return monitoring.OutcomeOK
}

// observeToolRound records one round's tool calls: how long running them
// took and whether any failed.
func observeToolRound(ctx context.Context, depth int, results []*ExecutionResult, err error, d time.Duration) {
	outcome := monitoring.OutcomeOf(err)
	failed := 0
	for _, r := range results {
		switch toolCallOutcome(ctx, r) {
		case monitoring.OutcomeCancelled:
			failed++
			outcome = monitoring.OutcomeCancelled
		case monitoring.OutcomeError:
			failed++
			if outcome == monitoring.OutcomeOK {
				outcome = monitoring.OutcomeError
			}
		}
	}
	monitoring.Perf().ToolRoundDuration.At(outcome).ObserveDuration(d)
	logging.FromContext(ctx).Info("tool round",
		"depth", depth,
		"calls", len(results),
		"failed", failed,
		"outcome", monitoring.OutcomeLabel.Values[outcome],
		"duration_ms", d.Milliseconds())
}

package gateway

import (
	"context"
	"time"

	"conduit/internal/logging"
	"conduit/internal/monitoring"
	"conduit/internal/protocol"
)

// What the WebSocket sink measures of a streamed reply, and the frame
// times it stamps (docs/performance.md, docs/rich-client.md "Trace id and
// frame times").

// stampFrameTime sets t_ms on a stream frame: the gateway's monotonic
// clock as the frame is handed to the send path. One reading per frame, so
// the starting connection and every mirror see the same value. A catch-up
// replays stream_start with the time it was first sent; a merged catch-up
// delta carries the time of the last delta merged into it.
func stampFrameTime(msg interface{}) {
	switch m := msg.(type) {
	case *protocol.StreamDelta:
		m.TMs = monitoring.MonoMs()
	case *protocol.StreamStart:
		m.TMs = monitoring.MonoMs()
	case *protocol.StreamEnd:
		m.TMs = monitoring.MonoMs()
	}
}

// countDelta counts one stream delta of the reply and notes when the
// first one came.
func (s *wsTurnSink) countDelta() {
	if s.deltas.Add(1) == 1 && !s.began.IsZero() {
		d := int64(time.Since(s.began))
		if d <= 0 {
			d = 1
		}
		s.firstDelta.CompareAndSwap(0, d)
	}
}

// turnOutcome is how a turn that began ended, as a monitoring outcome.
func turnOutcome(res *TurnResult) int {
	switch {
	case res == nil:
		return monitoring.OutcomeError
	case res.Cancelled:
		return monitoring.OutcomeCancelled
	case res.Err != nil:
		return monitoring.OutcomeError
	}
	return monitoring.OutcomeOK
}

// observeTurn records the streamed reply once, when the turn finishes: how
// many deltas it sent, how long the first took and how long the turn ran.
// A turn that never began (dropped while queued, folded into the running
// turn, refused) is not a streamed reply and records nothing.
func (s *wsTurnSink) observeTurn(ctx context.Context, res *TurnResult) {
	if s.began.IsZero() || s.observed {
		return
	}
	s.observed = true
	outcome := turnOutcome(res)
	total := time.Since(s.began)
	deltas := s.deltas.Load()
	first := time.Duration(s.firstDelta.Load())

	p := monitoring.Perf()
	p.WSTurnDeltas.At(outcome).Observe(deltas)
	p.WSTurnDuration.At(outcome).ObserveDuration(total)
	if first > 0 {
		p.WSTurnFirstDelta.At(outcome).ObserveDuration(first)
	}

	if s.g == nil {
		return
	}
	args := []any{
		"session_key", s.sessionKey,
		"outcome", monitoring.OutcomeLabel.Values[outcome],
		"deltas", deltas,
		"duration_ms", total.Milliseconds(),
	}
	if first > 0 {
		args = append(args, "first_delta_ms", first.Milliseconds())
	}
	logging.With(ctx, s.g.logger).Info("ws stream finished", args...)
}

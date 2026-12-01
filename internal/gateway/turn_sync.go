package gateway

import (
	"context"
	"errors"
	"net/http"
)

// testMessageTurnResponse is the mapped outcome of a synchronous turn run
// for an HTTP client (bd-gt3d): the HTTP status and the JSON body to
// deliver. It exists so the /api/test/message handler and any goroutine
// entry point that runs a turn and surfaces an HTTP-shaped reply share one
// error taxonomy (bd-tgy6) instead of drifting.
type testMessageTurnResponse struct {
	status int
	body   map[string]interface{}
}

// runTurnSync runs one agent turn synchronously and maps the TurnResult to
// the HTTP response the client should receive, applying the bd-tgy6 error
// taxonomy: provider failures map to 502 provider_error, turns that never
// ran to 503 turn_cancelled / turn_dropped, and a turn that panicked inside
// Run (bd-ufx7) to 500 turn_panic. A normal turn returns 200. Run recovers
// turn-body panics itself (bd-ufx7), so this function never panics from the
// turn; the recover middleware around /api/test/message is the backstop for
// handler-code panics outside the turn.
func (g *Gateway) runTurnSync(ctx context.Context, req TurnRequest) testMessageTurnResponse {
	res := g.turns().Run(ctx, req, discardTurnSink{})
	if res.Err != nil {
		g.logger.Error("test message: error generating AI response", "error", res.Err)
		if errors.Is(res.Err, errTurnPanicked) {
			return errorTurnResponse(http.StatusInternalServerError, "turn_panic",
				"agent turn panicked", res.Err.Error())
		}
		if res.Cancelled || res.Dropped || errors.Is(res.Err, context.Canceled) || errors.Is(res.Err, context.DeadlineExceeded) {
			code := "turn_cancelled"
			if res.Dropped {
				code = "turn_dropped"
			}
			return errorTurnResponse(http.StatusServiceUnavailable, code,
				"agent turn did not complete", res.Err.Error())
		}
		return errorTurnResponse(http.StatusBadGateway, "provider_error",
			"agent turn failed mid-flight", res.Err.Error())
	}
	steps := 0
	if res.Response != nil {
		steps = res.Response.GetSteps()
	}
	return testMessageTurnResponse{status: http.StatusOK, body: map[string]interface{}{
		"success":  true,
		"response": res.Raw,
		"usage":    res.Usage,
		"steps":    steps,
	}}
}

// errorTurnResponse builds the bd-tgy6 JSON error shape used by both the
// HTTP handler and goroutine entry points that surface HTTP-shaped replies.
func errorTurnResponse(status int, code, message, details string) testMessageTurnResponse {
	return testMessageTurnResponse{status: status, body: map[string]interface{}{
		"error":   message,
		"code":    code,
		"details": details,
	}}
}

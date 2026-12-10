package tools

import (
	"context"
	"fmt"
	"time"

	"conduit/internal/ai"
	"conduit/internal/principal"
	"conduit/internal/tools/types"
)

type maxRoundsKey struct{}

// WithMaxToolRounds caps the tool rounds of the turn in ctx at n when n is
// lower than the engine's max_tool_chains (a member's max_tool_rounds,
// multi-user design 5.7). n <= 0 leaves the engine's limit.
func WithMaxToolRounds(ctx context.Context, n int) context.Context {
	return context.WithValue(ctx, maxRoundsKey{}, n)
}

// maxChainsFor is the chain limit for the turn in ctx: the engine's, or a
// lower per-turn cap.
func (e *ExecutionEngine) maxChainsFor(ctx context.Context) int {
	if n, _ := ctx.Value(maxRoundsKey{}).(int); n > 0 && n < e.maxChains {
		return n
	}
	return e.maxChains
}

type roundGuardKey struct{}

// RoundGuard is asked before each tool round of a turn; a non-empty answer
// ends the turn there with that text as the reply (a member's budget ran
// out mid-turn, multi-user design 5.7). The rounds already run are kept
// and charged.
type RoundGuard func() string

// WithRoundGuard attaches g to the turn in ctx.
func WithRoundGuard(ctx context.Context, g RoundGuard) context.Context {
	return context.WithValue(ctx, roundGuardKey{}, g)
}

func roundGuardStop(ctx context.Context) string {
	if g, _ := ctx.Value(roundGuardKey{}).(RoundGuard); g != nil {
		return g()
	}
	return ""
}

// memberMaxFetchesPerRound bounds a member's parallel WebFetch calls in one
// round: each is a full page download on the owner's bandwidth and lands
// in the context the member pays for.
const memberMaxFetchesPerRound = 3

// memberFetchOverflow returns, for a member's round, which calls are
// WebFetch calls beyond memberMaxFetchesPerRound (nil when none are).
func memberFetchOverflow(ctx context.Context, calls []ai.ToolCall) map[int]bool {
	if p, _ := principal.From(ctx); !p.IsMember() {
		return nil
	}
	var over map[int]bool
	n := 0
	for i, c := range calls {
		if normalizeToolName(c.Name) != "webfetch" {
			continue
		}
		if n++; n > memberMaxFetchesPerRound {
			if over == nil {
				over = map[int]bool{}
			}
			over[i] = true
		}
	}
	return over
}

// executeWithRefusals runs the calls not in refused and answers the others
// with a refusal, keeping the original order.
func (e *ExecutionEngine) executeWithRefusals(ctx context.Context, calls []ai.ToolCall, refused map[int]bool) ([]*ExecutionResult, error) {
	run := make([]ai.ToolCall, 0, len(calls))
	for i, c := range calls {
		if !refused[i] {
			run = append(run, c)
		}
	}
	ran, err := e.ExecuteToolCalls(ctx, run)
	if err != nil {
		return nil, err
	}
	out := make([]*ExecutionResult, len(calls))
	j := 0
	for i := range calls {
		if refused[i] {
			call := calls[i]
			out[i] = &ExecutionResult{ToolCall: &call, ExecutedAt: time.Now(),
				Result: types.NewErrorResult("rate_limited",
					fmt.Sprintf("at most %d WebFetch calls run in one step; fetch the rest in a later step", memberMaxFetchesPerRound))}
			continue
		}
		out[i] = ran[j]
		j++
	}
	return out, nil
}

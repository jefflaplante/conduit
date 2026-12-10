package tools

import "context"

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

package ai

import (
	"context"
	"log"
)

type fallbackGateKey struct{}

// WithFallbackGate limits which model may take over a turn's calls when its
// own route fails (quota, timeout and empty-reply fallbacks): a model allow
// refuses is not tried and the original error stands. Household members'
// turns carry one, so a fallback never leaves the models the owner chose
// for them. Without a gate every configured fallback is used.
func WithFallbackGate(ctx context.Context, allow func(model string) bool) context.Context {
	return context.WithValue(ctx, fallbackGateKey{}, allow)
}

func fallbackAllowed(ctx context.Context, model string) bool {
	allow, _ := ctx.Value(fallbackGateKey{}).(func(string) bool)
	if allow == nil || allow(model) {
		return true
	}
	log.Printf("[Router] fallback model %q is not allowed for this turn; not used", model)
	return false
}

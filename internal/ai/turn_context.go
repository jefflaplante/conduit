package ai

import (
	"context"
	"strings"
)

// Per-turn context. The agent marks the prompt sections that change from
// turn to turn (clock, wake source, display, situation) as Dynamic. They are
// sent at the start of the CURRENT user message, not in the system message:
// provider prefix caches match from the first byte, so a clock ahead of the
// conversation made the whole history a cache miss every time the minute
// changed. Stored history never carries the block, so a turn's request
// shares everything up to its own user message with the next one.

const (
	turnContextOpen  = "<turn_context>\n"
	turnContextClose = "\n</turn_context>"
)

// PromptText is the text a provider sends for the message: Content, with the
// turn context in front of it when the message carries one.
func (m ChatMessage) PromptText() string {
	if m.TurnContext == "" {
		return m.Content
	}
	text := turnContextOpen + m.TurnContext + turnContextClose
	if m.Content == "" {
		return text
	}
	return text + "\n\n" + m.Content
}

// splitTurnContext separates the agent's prompt blocks into the byte-stable
// ones, which form the system message, and the joined text of the dynamic
// ones, which goes on the current user message.
func splitTurnContext(blocks []SystemBlock) (static []SystemBlock, turnContext string) {
	var dynamic []string
	for _, b := range blocks {
		switch {
		case !b.Dynamic:
			static = append(static, b)
		case b.Text != "":
			dynamic = append(dynamic, b.Text)
		}
	}
	return static, strings.Join(dynamic, "\n\n")
}

type turnModelKey struct{}

// WithTurnModel records the model the router resolved for the turn, so the
// agent's prompt can name it.
func WithTurnModel(ctx context.Context, model string) context.Context {
	if model == "" {
		return ctx
	}
	return context.WithValue(ctx, turnModelKey{}, model)
}

// TurnModel is the model set by WithTurnModel, "" when none.
func TurnModel(ctx context.Context) string {
	model, _ := ctx.Value(turnModelKey{}).(string)
	return model
}

// withTurnModel puts the model that serves the turn's resolved route on ctx.
func (r *Router) withTurnModel(ctx context.Context, provider, model string) context.Context {
	_, model = r.effectiveRoute(provider, model)
	return WithTurnModel(ctx, model)
}

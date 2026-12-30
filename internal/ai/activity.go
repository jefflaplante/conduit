package ai

import (
	"context"

	"conduit/internal/activity"
	"conduit/internal/models"
)

// activity.go reports every provider call to the live record `conduit top`
// reads (internal/activity, docs/top.md): the wait for a slot, the request,
// each piece of output and the end. It works whether or not the call log is
// on, and holds counts and names only.

// beginActivity opens the call's live record on obs.
func (r *Router) beginActivity(ctx context.Context, providerName, model string, obs *callObs) {
	if obs == nil {
		return
	}
	if model == "" && r != nil {
		r.mu.RLock()
		model = r.providerMeta[providerName].DefaultModel
		r.mu.RUnlock()
	}
	phase := ""
	if ctx != nil {
		if st, ok := ctx.Value(callStateKey{}).(*callState); ok {
			phase = st.phase
		}
	}
	obs.act = activity.Default().Begin(ctx, providerName, stripRoutePrefix(providerName, model), phase)
}

// stripRoutePrefix drops a leading "<provider>/" from model: both are shown
// side by side.
func stripRoutePrefix(provider, model string) string {
	if n := len(provider); len(model) > n+1 && model[:n] == provider && model[n] == '/' {
		return model[n+1:]
	}
	return model
}

// sentActivity marks the slot as taken and returns release wrapped so that
// a call whose provider panicked does not stay in the live record.
func (o *callObs) sentActivity(release func()) func() {
	if o == nil || o.act == nil {
		return release
	}
	o.act.Sent()
	return func() {
		o.act.Abandon() // no-op after endActivity
		release()
	}
}

// endActivity closes the live record with what the call reported.
func (o *callObs) endActivity(resp *GenerateResponse, err error) {
	if o == nil || o.act == nil {
		return
	}
	res := activity.Result{Failed: err != nil}
	if resp != nil {
		u := resp.Usage
		res.PromptTokens = u.PromptTokens + u.CacheCreationInputTokens
		res.CachedTokens = u.CacheReadInputTokens
		res.OutputTokens = u.CompletionTokens
		res.CostUSD = u.CostUSD
		res.HiddenTokens = resp.Timing.ReasoningTokens
		res.Server = resp.Timing.ServerTiming
	}
	o.act.End(res)
}

// countOpenAIDelta counts one streamed delta: answer text, thinking in any
// of its forms, and tool call arguments. A server that writes thinking into
// the content as <think> text has it counted as text; the total is what
// matters.
func countOpenAIDelta(act *activity.Call, delta map[string]interface{}) {
	if act == nil {
		return
	}
	for _, form := range []reasoningForm{reasoningContentField, reasoningField} {
		if s, ok := delta[string(form)].(string); ok && s != "" {
			act.Chunk(activity.Thinking, len(s))
			break
		}
	}
	switch content := delta["content"].(type) {
	case string:
		if content != "" {
			act.Chunk(activity.Text, len(content))
		}
	case []interface{}:
		for _, raw := range content {
			part, _ := raw.(map[string]interface{})
			if part["type"] == "thinking" {
				if n := len(partText(part["thinking"])); n > 0 {
					act.Chunk(activity.Thinking, n)
				}
			} else if n := len(partText(raw)); n > 0 {
				act.Chunk(activity.Text, n)
			}
		}
	}
	calls, _ := delta["tool_calls"].([]interface{})
	for _, raw := range calls {
		tc, _ := raw.(map[string]interface{})
		fn, _ := tc["function"].(map[string]interface{})
		name, _ := fn["name"].(string)
		args, _ := fn["arguments"].(string)
		if n := len(name) + len(args); n > 0 {
			act.Chunk(activity.ToolArgs, n)
		}
	}
}

// countAnthropicEvent counts one stream event. Thinking arrives in event
// types the reader skips, so it is marked but not measured: the call shows
// as thinking, and its speed counts from the block's start.
func countAnthropicEvent(act *activity.Call, ev *models.StreamEvent) {
	switch ev.Type {
	case models.EventContentBlockStart:
		if cb := ev.ContentBlock; cb != nil {
			switch cb.Type {
			case models.BlockToolUse:
				act.Chunk(activity.ToolArgs, len(cb.Name))
			case "thinking", "redacted_thinking":
				act.Chunk(activity.Thinking, 0)
			}
		}
	case models.EventContentBlockDelta:
		d := ev.Delta
		if d == nil {
			return
		}
		switch d.Type {
		case models.DeltaText:
			act.Chunk(activity.Text, len(d.Text))
		case models.DeltaInputJSON:
			act.Chunk(activity.ToolArgs, len(d.PartialJSON))
		case "thinking_delta", "signature_delta":
			act.Chunk(activity.Thinking, 0)
		}
	}
}

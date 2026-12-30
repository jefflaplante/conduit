package tools

import (
	"conduit/internal/ai"
	"conduit/internal/tools/types"
)

// callUnwrapper is implemented by a tool whose call stands for a call of
// another registered tool (plugins.OnDemandTool). Unwrap returns that tool
// and its arguments, or false when the call is the tool's own.
type callUnwrapper interface {
	Unwrap(args map[string]interface{}) (name string, inner map[string]interface{}, ok bool)
}

// unwrapCall replaces a call that stands for another tool's by that call,
// before anything looks at it. Policy, approvals, the turn ledger, the
// untrusted envelope, timeouts and what clients are shown all go by the
// tool that really runs. The call keeps its id, so the result answers the
// call the model made, which stays in the history as it was made.
func (e *ExecutionEngine) unwrapCall(call ai.ToolCall) ai.ToolCall {
	r, ok := e.registry.(interface {
		lookupTool(name string) (types.Tool, bool)
	})
	if !ok {
		return call
	}
	t, _ := r.lookupTool(call.Name)
	u, ok := t.(callUnwrapper)
	if !ok {
		return call
	}
	if name, inner, ok := u.Unwrap(call.Args); ok {
		return ai.ToolCall{ID: call.ID, Name: name, Args: inner}
	}
	return call
}

// unwrapCalls is unwrapCall for a round; the caller's slice, which the
// turn's history shares, is not changed.
func (e *ExecutionEngine) unwrapCalls(calls []ai.ToolCall) []ai.ToolCall {
	out := make([]ai.ToolCall, len(calls))
	for i, c := range calls {
		out[i] = e.unwrapCall(c)
	}
	return out
}

func (r *Registry) lookupTool(name string) (types.Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return t, ok
}

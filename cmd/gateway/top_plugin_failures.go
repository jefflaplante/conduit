package main

import (
	"context"
	"errors"
	"fmt"

	"conduit/internal/plugins"
	"conduit/internal/top"
	"conduit/internal/topui"
)

// The System page's controls for failed jobs (docs/top.md, "Failed jobs").
// Taps only, like those for jobs: the agent has its Cron tool.

var failureChanges = []string{"failures", topui.FailureView, "jobs", topui.JobView}

func failureTools() []plugins.Tool {
	str := func(s string) map[string]any { return map[string]any{"type": "string", "description": s} }
	tool := func(name, what string, more map[string]any) plugins.Tool {
		props := map[string]any{"failure": str("The failure's id."), "rev": str("The state of the failure this is about; one that has changed since is left alone.")}
		for k, v := range more {
			props[k] = v
		}
		return plugins.Tool{Name: name, Description: what, Effect: "write", Origins: []string{plugins.OriginTap, plugins.OriginCLI}, Changes: failureChanges,
			InputSchema: map[string]any{"type": "object", "required": []any{"failure"}, "properties": props}}
	}
	return []plugins.Tool{
		tool(topui.RetryFailureTool, "Runs the job of a failure again now.", nil),
		tool(topui.MarkFailureTool, "Marks the failure of a job as seen, resolved or open, or writes a note on it.", map[string]any{
			"state": map[string]any{"type": "string", "enum": []any{top.FailureOpen, top.FailureSeen, top.FailureResolved}}, "note": str("The note; it replaces the one before.")}),
	}
}

func isFailureTool(name string) bool {
	return name == topui.RetryFailureTool || name == topui.MarkFailureTool
}

func (p topPlugin) callFailure(ctx context.Context, tool string, args map[string]any) (string, error) {
	id, _ := args["failure"].(string)
	if id == "" {
		return "", errors.New("name the failure")
	}
	req := top.FailureRequest{ID: id, Action: top.FailureRetry}
	req.Rev, _ = args["rev"].(string)
	if tool == topui.MarkFailureTool {
		req.Action, _ = args["state"].(string)
		if n, ok := args["note"].(string); ok {
			req.Note = &n
		}
		switch req.Action {
		case top.FailureOpen, top.FailureSeen, top.FailureResolved:
		case "":
			if req.Note == nil {
				return "", errors.New("give a state or a note")
			}
			req.Action = top.FailureNote
		default:
			return "", fmt.Errorf("unknown state %q", req.Action)
		}
	}
	f, err := p.failure(ctx, req)
	if err != nil {
		return "", err
	}
	switch req.Action {
	case top.FailureRetry:
		return "Started " + f.Name + " again.", nil
	case top.FailureNote:
		return "Saved the note.", nil
	}
	return f.Name + ": " + req.Action + ".", nil
}

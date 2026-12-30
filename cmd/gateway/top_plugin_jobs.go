package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"conduit/internal/plugins"
	"conduit/internal/top"
	"conduit/internal/topui"
)

// The System page's controls for scheduled jobs (docs/top.md, "Cron
// jobs"). The owner's taps only: the agent has its own Cron tool, with its
// own approvals, and a call it makes to these asks the owner first.

func jobTools() []plugins.Tool {
	str := func(s string) map[string]any { return map[string]any{"type": "string", "description": s} }
	tool := func(name, what string, more map[string]any) plugins.Tool {
		props := map[string]any{"job": str("The job's id."), "rev": str("The state of the job this is about; it alone names the job too. A job that has changed since is left alone.")}
		for k, v := range more {
			props[k] = v
		}
		return plugins.Tool{Name: name, Description: what, Effect: "write", Origins: []string{plugins.OriginTap, plugins.OriginCLI},
			Changes:     []string{"jobs", topui.JobView, "running"},
			InputSchema: map[string]any{"type": "object", "properties": props}}
	}
	return []plugins.Tool{
		tool(topui.RunJobTool, "Runs a scheduled job now, outside its schedule.", nil),
		tool(topui.StopJobTool, "Stops a job's run in progress; the job keeps its schedule.", nil),
		tool(topui.PauseJobTool, "Pauses a scheduled job, or resumes a paused one.", nil),
		tool(topui.ChangeJobTool, "Changes a scheduled job: its name, schedule, model or prompt. What is left out stays.", map[string]any{
			"name": str("The new name."), "schedule": str("The new schedule: every 15 min, weekdays 7:30, or a cron expression."),
			"model": str("An alias or provider/model; \"default\" for the default."), "prompt": str("The new prompt.")}),
		tool(topui.RemoveJobTool, "Removes a scheduled job and its history.", nil),
	}
}

func isJobTool(name string) bool {
	switch name {
	case topui.RunJobTool, topui.StopJobTool, topui.PauseJobTool, topui.ChangeJobTool, topui.RemoveJobTool:
		return true
	}
	return false
}

func (p topPlugin) callJob(ctx context.Context, tool string, args map[string]any) (string, error) {
	get := func(k string) *string {
		if s, ok := args[k].(string); ok {
			return &s
		}
		return nil
	}
	id, rev := get("job"), get("rev")
	s, err := p.ask(ctx)
	if err != nil {
		return "", err
	}
	var job *top.Job
	for i, j := range s.Jobs {
		if (id != nil && (j.ID == *id || topui.JobRef(j.ID) == *id)) || (id == nil && rev != nil && j.Rev == *rev) {
			job = &s.Jobs[i]
		}
	}
	switch {
	case id == nil && rev == nil:
		return "", errors.New("name the job")
	case job == nil && id == nil:
		return "", errors.New("that job has changed or is gone: look again")
	case job == nil:
		return "", errors.New("there is no such job any more")
	}
	req := top.JobRequest{ID: job.ID, Rev: job.Rev}
	if rev != nil {
		req.Rev = *rev
	}
	switch tool {
	case topui.RunJobTool:
		req.Action = top.JobRun
	case topui.StopJobTool:
		req.Action = top.JobStop
	case topui.PauseJobTool:
		req.Action = top.JobPause
		if !job.Enabled {
			req.Action = top.JobResume
		}
	case topui.RemoveJobTool:
		req.Action = top.JobRemove
	case topui.ChangeJobTool:
		req.Action = top.JobSet
		req.Name, req.Schedule, req.Model, req.Prompt = get("name"), get("schedule"), get("model"), get("prompt")
		if req.Model != nil && *req.Model == topui.DefaultModel {
			*req.Model = ""
		}
		if req.Prompt != nil {
			// A client that knows no long fields gives the text back on
			// one line: without other changes that is no change.
			whole, err := p.job(ctx, top.JobRequest{ID: job.ID, Action: top.JobGet})
			if err != nil {
				return "", err
			}
			if strings.Join(strings.Fields(whole.Prompt), " ") == strings.Join(strings.Fields(*req.Prompt), " ") {
				req.Prompt = nil
			}
		}
	}
	j, err := p.job(ctx, req)
	if err != nil {
		return "", err
	}
	switch req.Action {
	case top.JobRun:
		return "Started " + j.Name + ".", nil
	case top.JobStop:
		return "Stopped the run of " + j.Name + ".", nil
	case top.JobPause:
		return "Paused " + j.Name + ".", nil
	case top.JobResume:
		return "Resumed " + j.Name + ".", nil
	case top.JobRemove:
		return "Removed " + j.Name + ".", nil
	}
	return fmt.Sprintf("Saved %s, %s.", j.Name, j.When), nil
}

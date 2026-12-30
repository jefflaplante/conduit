package scheduling

import (
	"fmt"
	"strings"
	"time"

	toolargs "conduit/internal/tools/args"
	"conduit/internal/tools/types"
)

// maxListedFailures bounds what one call shows the model.
const maxListedFailures = 20

func (t *CronTool) failureService() types.JobFailureService {
	if t.services == nil || t.services.Gateway == nil {
		return nil
	}
	s, _ := t.services.Gateway.(types.JobFailureService)
	return s
}

func refuse(f string, a ...any) (*types.ToolResult, error) {
	return &types.ToolResult{Success: false, Error: fmt.Sprintf(f, a...)}, nil
}

func (t *CronTool) listFailures() (*types.ToolResult, error) {
	s := t.failureService()
	if s == nil {
		return refuse("the failures of jobs are not available")
	}
	var b strings.Builder
	open, resolved, shown := 0, 0, 0
	for _, f := range s.JobFailures() {
		if f.State == "resolved" {
			resolved++
			continue
		}
		open++
		if shown == maxListedFailures {
			continue
		}
		shown++
		state := f.State
		if f.JobState != "" {
			state += ", the job is " + f.JobState
		}
		fmt.Fprintf(&b, "failureId %s: %s (jobId %s), %s, %s\n   %d time(s), first %s, last %s\n   %s\n", f.ID, f.JobName, f.JobID, state, f.Cause,
			f.Count, f.First.Format(time.RFC3339), f.Last.Format(time.RFC3339), f.Error)
		if f.Hint != "" {
			fmt.Fprintf(&b, "   Hint: %s\n", f.Hint)
		}
		if f.Note != "" {
			fmt.Fprintf(&b, "   Note: %s\n", f.Note)
		}
	}
	head := "No failures of scheduled jobs need a look."
	if open > 0 {
		head = fmt.Sprintf("%d failure(s) of scheduled jobs to look at:\n", open)
	}
	if shown < open {
		fmt.Fprintf(&b, "and %d more\n", open-shown)
	}
	return &types.ToolResult{Success: true, Content: strings.TrimSpace(head + "\n" + b.String()),
		Data: map[string]interface{}{"unresolved": open, "resolved": resolved}}, nil
}

func (t *CronTool) resolveFailure(args map[string]interface{}) (*types.ToolResult, error) {
	s := t.failureService()
	if s == nil {
		return refuse("the failures of jobs are not available")
	}
	id := toolargs.GetString(args, "failureId", "")
	if id == "" {
		return refuse("failureId parameter is required (action=failures shows it)")
	}
	if err := s.ResolveJobFailure(id, toolargs.GetString(args, "note", "")); err != nil {
		return refuse("failed to resolve: %v", err)
	}
	return &types.ToolResult{Success: true, Content: fmt.Sprintf("Failure %s is resolved. It opens again if the same error comes back.", id),
		Data: map[string]interface{}{"failureId": id}}, nil
}

package scheduling

// cron_confirm.go asks the owner before a job is cancelled or disabled. A
// lost job is only noticed when it fails to run.

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"conduit/internal/approval"
	"conduit/internal/tools/approvalgate"
	"conduit/internal/tools/types"
)

// confirmJobs asks the owner before run stops jobs. verb is "Cancel" or
// "Disable". Unattended work the owner set up runs at once. After approval
// run is called only if every job is still the one the owner was shown.
func (t *CronTool) confirmJobs(ctx context.Context, verb string, jobs []*types.SchedulerJob, run func() (*types.ToolResult, error)) (*types.ToolResult, error) {
	if approvalgate.OwnerArranged(ctx) {
		return run()
	}

	shown := make([]string, len(jobs))
	names := make([]string, len(jobs))
	ids := make([]string, len(jobs))
	params := map[string]string{"verb": verb}
	for i, j := range jobs {
		names[i] = jobLabel(j)
		ids[i] = j.ID
		shown[i] = fmt.Sprintf("%s (id %s, schedule %s): %s", names[i], j.ID, j.Schedule,
			approvalgate.Clip(approvalgate.RedactCommand(j.Command), 200))
		params["job:"+j.ID] = jobIdentity(j)
	}
	sort.Strings(ids)

	what := "job " + names[0]
	if len(jobs) > 1 {
		what = fmt.Sprintf("%d jobs", len(jobs))
	}
	effect := "the job is removed and has to be scheduled again to come back"
	if verb == "Disable" {
		effect = "it stops running until it is enabled again"
	}
	op := approvalgate.Operation{
		Kind:  "cron." + strings.ToLower(verb),
		Title: verb + " " + what,
		Fields: []approval.Field{
			{Name: "Jobs", Value: approvalgate.Clip(strings.Join(shown, "\n"), approvalgate.MaxFieldRunes)},
			{Name: "Effect", Value: effect},
		},
		Params:  params,
		Audit:   map[string]string{"jobs": approvalgate.Clip(strings.Join(ids, ","), 200)},
		Summary: fmt.Sprintf("the request to %s %s", strings.ToLower(verb), what),
		Data:    map[string]interface{}{"jobIds": ids, "requires_approval": true},
	}
	return approvalgate.Request(ctx, t.services.Approvals, op, func(context.Context) (*types.ToolResult, error) {
		for _, id := range ids {
			now := t.findJob(id)
			if now == nil || jobIdentity(now) != params["job:"+id] {
				return &types.ToolResult{Error: fmt.Sprintf("job %s changed since you were asked, so nothing was done", id)}, nil
			}
		}
		return run()
	}), nil
}

// findJob returns the job with this id, or nil.
func (t *CronTool) findJob(id string) *types.SchedulerJob {
	for _, j := range t.services.Gateway.ListJobs() {
		if j != nil && j.ID == id {
			return j
		}
	}
	return nil
}

// jobLabel is the job's name on one line, or its id.
func jobLabel(j *types.SchedulerJob) string {
	if name := strings.Join(strings.Fields(j.Name), " "); name != "" {
		return fmt.Sprintf("%q", approvalgate.Clip(name, 80))
	}
	return j.ID
}

// jobIdentity is what makes a job the one the owner was shown.
func jobIdentity(j *types.SchedulerJob) string {
	return fmt.Sprintf("%q %q %q %q", j.Name, j.Type, j.Schedule, j.Command)
}

package scheduling

import (
	"context"
	"fmt"
	"time"

	toolargs "conduit/internal/tools/args"
	"conduit/internal/tools/types"
)

// CronTool manages scheduled jobs via the gateway's scheduler
type CronTool struct {
	services *types.ToolServices
	now      func() time.Time // clock for nextRun; nil = time.Now (tests inject)
	// commandPolicy vets system-job shell commands (the Bash denylist,
	// wired by the registry). Nil refuses every system job (C2).
	commandPolicy CommandPolicy
}

func NewCronTool(services *types.ToolServices) *CronTool {
	return &CronTool{services: services}
}

func (t *CronTool) Name() string {
	return "Cron"
}

func (t *CronTool) Description() string {
	return `Schedule recurring tasks and reminders, and manage scheduled jobs.

To schedule, pass action=schedule and command with either schedule (recurring, or once with oneshot) or delayMinutes (runs once).
Job types (jobType):
- "go" (default): command is a prompt you run at that time; the reply goes to the current chat.
- "system": command is a shell command in the system crontab, no model involved. Needs the owner's approval in chat, so it is refused in cron, heartbeat and sub-agent turns; commands blocked for Bash are refused too.

Examples:
- Reminder: action=schedule, delayMinutes=30, command="Remind the user to check email"
- Daily, in a time zone: action=schedule, schedule="0 9 * * *", timezone="America/Los_Angeles", command="Write the daily briefing"
- Shell backup: action=schedule, schedule="0 2 * * *", jobType="system", command="/usr/local/bin/backup.sh"`
}

func (t *CronTool) Parameters() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"action": map[string]interface{}{
				"type":        "string",
				"enum":        []string{"schedule", "list", "cancel", "run", "enable", "disable", "status", "failures", "resolve_failure", "heartbeat_list", "heartbeat_enable", "heartbeat_disable", "heartbeat_status"},
				"description": "cancel, run, enable and disable need jobId (list shows it). failures lists what went wrong with jobs and a hint for each; a later run that succeeds resolves an entry by itself. The heartbeat_* actions act on all heartbeat jobs at once.",
			},
			"schedule": map[string]interface{}{
				"type":        "string",
				"description": "Five-field cron expression, e.g. '0 9 * * 1' (Mondays 9:00) or '*/15 * * * *'",
			},
			"command": map[string]interface{}{
				"type":        "string",
				"description": "Prompt (go jobs) or shell command (system jobs)",
			},
			"name": map[string]interface{}{
				"type":        "string",
				"description": "Human-readable job name",
			},
			"jobType": map[string]interface{}{
				"type":        "string",
				"enum":        []string{"go", "system"},
				"description": "What command is",
				"default":     "go",
			},
			"model": map[string]interface{}{
				"type":        "string",
				"description": "Model for a go job, e.g. 'haiku'; omit for the default",
			},
			"jobId": map[string]interface{}{
				"type":        "string",
				"description": "Job to cancel, run, enable or disable",
			},
			"failureId": map[string]interface{}{
				"type":        "string",
				"description": "Entry for resolve_failure",
			},
			"note": map[string]interface{}{
				"type":        "string",
				"description": "With resolve_failure: what was wrong and what was done",
			},
			"oneshot": map[string]interface{}{
				"type":        "boolean",
				"description": "With schedule: run once, then delete the job",
				"default":     false,
			},
			"timezone": map[string]interface{}{
				"type":        "string",
				"description": "IANA time zone for schedule, e.g. 'America/Los_Angeles'; omit for the server's. Not allowed with delayMinutes.",
			},
			"delayMinutes": map[string]interface{}{
				"type":        "integer",
				"description": "Run once, this many minutes from now, instead of schedule",
			},
			"skills": map[string]interface{}{
				"type":        "array",
				"items":       map[string]interface{}{"type": "string"},
				"description": "Load only these skills for the job, which keeps its prompt small; omit for all",
			},
		},
		"required": []string{"action"},
	}
}

func (t *CronTool) Execute(ctx context.Context, args map[string]interface{}) (*types.ToolResult, error) {
	action := toolargs.GetString(args, "action", "")

	switch action {
	case "schedule":
		return t.scheduleJob(ctx, args)
	case "list":
		return t.listJobs(ctx, args)
	case "cancel":
		return t.cancelJob(ctx, args)
	case "run":
		return t.runJob(ctx, args)
	case "enable":
		return t.enableJob(ctx, args)
	case "disable":
		return t.disableJob(ctx, args)
	case "status":
		return t.getStatus(ctx, args)
	case "failures":
		return t.listFailures()
	case "resolve_failure":
		return t.resolveFailure(args)
	case "heartbeat_list":
		return t.listHeartbeatJobs(ctx, args)
	case "heartbeat_enable":
		return t.enableHeartbeatJobs(ctx, args)
	case "heartbeat_disable":
		return t.disableHeartbeatJobs(ctx, args)
	case "heartbeat_status":
		return t.getHeartbeatStatus(ctx, args)
	default:
		return &types.ToolResult{
			Success: false,
			Error:   fmt.Sprintf("unknown action: %s", action),
		}, nil
	}
}

// SelfTest implements types.SelfTester for CronTool.
func (t *CronTool) SelfTest(ctx context.Context, opts *types.SelfTestOptions) *types.SelfTestResult {
	start := time.Now()

	if opts == nil {
		opts = types.DefaultSelfTestOptions()
	}

	result := &types.SelfTestResult{
		Status:       types.SelfTestStatusOK,
		Capabilities: []string{},
		TestedAt:     time.Now(),
	}

	deps := []types.DependencyStatus{}

	// Check Gateway service (provides scheduler)
	gatewayDep := types.DependencyStatus{
		Name:     "Gateway",
		Required: true,
	}

	if t.services == nil || t.services.Gateway == nil {
		gatewayDep.Available = false
		gatewayDep.Status = "not_configured"
		gatewayDep.Message = "Gateway service not available in ToolServices"
		result.Status = types.SelfTestStatusFailed
		result.Message = "Cron service is not available — gateway not configured"
		result.Suggestions = []string{
			"Verify gateway is running",
			"Check scheduler configuration",
		}
	} else {
		gatewayDep.Available = true
		gatewayDep.Status = "connected"
		result.Capabilities = []string{
			"schedule", "list", "cancel", "run", "enable", "disable", "status", "failures", "resolve_failure",
			"heartbeat_list", "heartbeat_enable", "heartbeat_disable", "heartbeat_status",
		}

		// Get scheduler status for verbose output
		if opts.Verbose {
			status := t.services.Gateway.GetSchedulerStatus()
			jobs := t.services.Gateway.ListJobs()
			result.Details = map[string]interface{}{
				"scheduler_status": status,
				"job_count":        len(jobs),
			}
		}

		result.Status = types.SelfTestStatusOK
		result.Message = "Cron tool is fully functional"
	}
	deps = append(deps, gatewayDep)

	result.Dependencies = deps
	result.TestDuration = time.Since(start)

	if opts.IncludeExamples && result.IsFunctional() {
		result.Examples = []types.ToolExample{
			{
				Name:        "Set a reminder",
				Description: "Schedule a reminder in 30 minutes",
				Args: map[string]interface{}{
					"action":       "schedule",
					"command":      "Remind the user to check email",
					"delayMinutes": 30,
				},
				Expected: "Reminder scheduled as a one-shot job",
			},
			{
				Name:        "List jobs",
				Description: "List all scheduled jobs",
				Args: map[string]interface{}{
					"action": "list",
				},
				Expected: "Returns list of scheduled jobs",
			},
			{
				Name:        "Schedule recurring task",
				Description: "Schedule a daily task at 9 AM",
				Args: map[string]interface{}{
					"action":   "schedule",
					"schedule": "0 9 * * *",
					"command":  "Generate daily briefing",
					"name":     "Daily Briefing",
				},
				Expected: "Job scheduled with cron expression",
			},
		}
	}

	return result
}

// IncludeDataInModelOutput opts this tool into having ToolResult.Data
// rendered for the model: ids and lists needed for follow-up calls live
// only in Data (conduit-31jg.39).
func (t *CronTool) IncludeDataInModelOutput() bool { return true }

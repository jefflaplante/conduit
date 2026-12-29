package scheduling

import (
	"context"
	"fmt"
	"strings"
	"time"

	"conduit/internal/principal"
	toolargs "conduit/internal/tools/args"
	"conduit/internal/tools/types"
)

// RemindersTool is a household member's reminders and scheduled tasks. It
// is member-only (the owner has Cron), reaches only the member's own list
// (ToolServices.For), and knows no shell job.
type RemindersTool struct {
	services *types.ToolServices
}

// NewRemindersTool creates the Reminders tool.
func NewRemindersTool(services *types.ToolServices) *RemindersTool {
	return &RemindersTool{services: services}
}

func (t *RemindersTool) Name() string { return "Reminders" }

func (t *RemindersTool) Description() string {
	return `Reminders and scheduled tasks of the person you are talking with. The message comes to this conversation at the time you set, also when nobody is here.

Actions:
- set: make one. Give text, and when: in_minutes, or at, with repeat for a recurring one
- list: what is set, with numbers and next times
- delete: remove one by number

Set one only when the person asks, and tell them the time from the answer. To change one, delete it and set a new one.
Examples: in 20 minutes: in_minutes=20. Every Monday and Thursday at 18:30: at="18:30", repeat="mon,thu". Once: at="2026-05-01 09:00".`
}

var reminderActions = []string{"set", "list", "delete"}

func (t *RemindersTool) Parameters() map[string]interface{} {
	str := func(d string) map[string]interface{} {
		return map[string]interface{}{"type": "string", "description": d}
	}
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"action": map[string]interface{}{"type": "string", "enum": reminderActions},
			"text":   str("The words of the reminder, such as \"Take the bread out\"; with task=true, what you should do then"),
			"task": map[string]interface{}{"type": "boolean",
				"description": "true: do the work in text at that time and send the result (look something up, sum something up). Default false: just send text"},
			"in_minutes": map[string]interface{}{"type": "integer", "description": "Once, this many minutes from now"},
			"at":         str("Time of day, such as 18:30; with a day: tomorrow 9:00, 2026-05-01 18:30"),
			"repeat":     str("daily, weekdays, weekends, weekly, monthly, hourly, or days such as mon,thu. Left out: once"),
			"timezone":   str("Only when the person is in another time zone than the clock you were given, such as Europe/Paris"),
			"id":         str("Number of the reminder to delete"),
		},
		"required": []string{"action"},
	}
}

func (t *RemindersTool) Execute(ctx context.Context, args map[string]interface{}) (*types.ToolResult, error) {
	fail := func(msg string) (*types.ToolResult, error) {
		return &types.ToolResult{Success: false, Error: msg}, nil
	}
	p, _ := principal.From(ctx)
	if !p.IsMember() {
		return fail("Reminders are only available in a household member's conversation")
	}
	svc := t.services.For(p).Reminders
	if svc == nil {
		return fail("reminders are not available for this account right now")
	}
	action := toolargs.GetString(args, "action", "")
	switch action {
	case "list":
		list, err := svc.List(ctx)
		if err != nil {
			return fail(err.Error())
		}
		return &types.ToolResult{Success: true, Content: ReminderList(list)}, nil
	case "set", "delete":
		// A task that runs by itself must not leave others behind, and
		// neither must text it read somewhere.
		if !types.LiveTurn(ctx) {
			return fail("reminders can only be changed while the person is here")
		}
	case "":
		return fail("action is required")
	default:
		return fail(fmt.Sprintf("unknown action: %s (use %s)", action, strings.Join(reminderActions, ", ")))
	}
	if action == "delete" {
		id := strings.TrimPrefix(strings.TrimSpace(fmt.Sprint(args["id"])), "#")
		text, err := svc.Delete(ctx, id)
		if err != nil {
			return fail(err.Error())
		}
		return &types.ToolResult{Success: true, Content: fmt.Sprintf("Deleted reminder %s: %s", id, text)}, nil
	}
	r, err := svc.Set(ctx, types.NewReminder{
		Text: toolargs.GetString(args, "text", ""), Task: toolargs.GetBool(args, "task", false),
		InMinutes: toolargs.GetInt(args, "in_minutes", 0), At: toolargs.GetString(args, "at", ""),
		Repeat: toolargs.GetString(args, "repeat", ""), Zone: toolargs.GetString(args, "timezone", ""),
	})
	if err != nil {
		return fail(err.Error())
	}
	return &types.ToolResult{Success: true, Content: "Set. " + ReminderLine(r)}, nil
}

// ReminderLine describes one reminder.
func ReminderLine(r types.Reminder) string {
	what := "Reminder"
	if r.Task {
		what = "Task"
	}
	line := fmt.Sprintf("%s %s: %s. Next: %s", what, r.ID, r.Text, r.At.Format("Monday 2 January 2006 15:04 MST"))
	if r.Schedule != "" {
		line += ", " + Describe(r.Schedule, r.At)
	}
	return line
}

// ReminderList describes them all.
func ReminderList(list []types.Reminder) string {
	if len(list) == 0 {
		return "No reminders are set."
	}
	lines := make([]string, len(list))
	for i, r := range list {
		lines[i] = ReminderLine(r)
	}
	return strings.Join(lines, "\n")
}

// SelfTest implements types.SelfTester.
func (t *RemindersTool) SelfTest(ctx context.Context, opts *types.SelfTestOptions) *types.SelfTestResult {
	start := time.Now()
	res := &types.SelfTestResult{Status: types.SelfTestStatusOK, Capabilities: reminderActions, TestedAt: start,
		Message: "Reminders are available in household members' conversations"}
	dep := types.DependencyStatus{Name: "MemberStores", Required: true, Available: t.services != nil && t.services.Members != nil, Status: "available"}
	if !dep.Available {
		dep.Status, res.Status = "not_configured", types.SelfTestStatusDegraded
		res.Message, res.Capabilities, res.UnavailableCapabilities = "no member stores are wired: Reminders refuses every call", nil, reminderActions
	}
	res.Dependencies = []types.DependencyStatus{dep}
	res.TestDuration = time.Since(start)
	return res
}

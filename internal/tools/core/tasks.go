package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"conduit/internal/taskrun"
	"conduit/internal/tools/types"
)

// TasksTool edits the running turn's task list (internal/taskrun). The
// gateway holds the list: it shows it to the user, carries open tasks over
// to the next turn, and sends a reply back that leaves tasks open.
type TasksTool struct{}

// NewTasksTool creates the Tasks tool.
func NewTasksTool() *TasksTool { return &TasksTool{} }

func (t *TasksTool) Name() string { return "Tasks" }

func (t *TasksTool) Description() string {
	return "Your task list for a job of several steps. The user sees it while you work, and it is kept when a run is cut off. " +
		"Use `set` once to write the steps, each one a result you can check, in order. " +
		"Use `update` as they end; the next pending task then starts by itself. " +
		"Send it in the same round as your next call, never alone."
}

func (t *TasksTool) Parameters() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"set": map[string]interface{}{
				"type":        "array",
				"items":       map[string]interface{}{"type": "string"},
				"description": fmt.Sprintf("The whole list, at most %d steps. Replaces the one before", taskrun.MaxTasks),
			},
			"update": map[string]interface{}{
				"type": "array",
				"items": map[string]interface{}{
					"type": "object",
					"properties": map[string]interface{}{
						"id":     map[string]interface{}{"type": "integer", "description": "Number in the list, from 1"},
						"status": map[string]interface{}{"type": "string", "enum": []string{"doing", "done", "blocked", "dropped", "pending"}},
						"note":   map[string]interface{}{"type": "string", "description": "Needed for blocked: why"},
					},
					"required": []string{"id", "status"},
				},
			},
		},
	}
}

func (t *TasksTool) Execute(ctx context.Context, args map[string]interface{}) (*types.ToolResult, error) {
	run := taskrun.From(ctx)
	if run == nil {
		return types.NewErrorResult("not_available", "there is no task list in this turn; go on without one"), nil
	}
	if raw, ok := args["set"]; ok && raw != nil {
		tasks, err := parseTasks(raw)
		if err == nil {
			err = run.SetTasks(tasks)
		}
		if err != nil {
			return types.NewErrorResult("invalid_parameter", "set: "+err.Error()), nil
		}
	}
	for _, u := range listArg(args["update"]) {
		m, _ := u.(map[string]interface{})
		n, err := taskNumber(m["id"])
		if err != nil {
			return types.NewErrorResult("invalid_parameter", "update: "+err.Error()), nil
		}
		word, _ := m["status"].(string)
		st, ok := taskrun.ParseStatus(word)
		if !ok {
			return types.NewErrorResult("invalid_parameter", fmt.Sprintf("update: unknown status %q for task %d; use doing, done, blocked, dropped or pending", word, n)), nil
		}
		note, _ := m["note"].(string)
		if err := run.SetStatus(n, st, note); err != nil {
			return types.NewErrorResult("invalid_parameter", "update: "+err.Error()), nil
		}
	}
	s := run.Snapshot()
	if len(s.Tasks) == 0 {
		return &types.ToolResult{Success: true, Content: "The list is empty."}, nil
	}
	return &types.ToolResult{Success: true, Content: taskrun.RenderTasks(s.Tasks)}, nil
}

// listArg reads an array argument, also when a model sent it as JSON text
// or sent its only item without the array.
func listArg(v interface{}) []interface{} {
	switch x := v.(type) {
	case []interface{}:
		return x
	case []string:
		out := make([]interface{}, len(x))
		for i := range x {
			out[i] = x[i]
		}
		return out
	case map[string]interface{}:
		return []interface{}{x}
	case string:
		var out []interface{}
		if json.Unmarshal([]byte(x), &out) == nil {
			return out
		}
		var one map[string]interface{}
		if json.Unmarshal([]byte(x), &one) == nil {
			return []interface{}{one}
		}
	}
	return nil
}

// parseTasks reads `set`: texts, or objects with text and status.
func parseTasks(v interface{}) ([]taskrun.Task, error) {
	items := listArg(v)
	if s, ok := v.(string); ok && items == nil {
		for _, line := range strings.Split(s, "\n") {
			if line = strings.TrimSpace(line); line != "" {
				items = append(items, line)
			}
		}
	}
	out := make([]taskrun.Task, 0, len(items))
	for i, it := range items {
		switch x := it.(type) {
		case string:
			out = append(out, taskrun.Task{Text: x})
		case map[string]interface{}:
			task := taskrun.Task{}
			for _, k := range []string{"text", "task", "title", "content", "description"} {
				if s, _ := x[k].(string); s != "" {
					task.Text = s
					break
				}
			}
			if s, _ := x["status"].(string); s != "" {
				task.Status, _ = taskrun.ParseStatus(s)
			}
			task.Note, _ = x["note"].(string)
			out = append(out, task)
		default:
			return nil, fmt.Errorf("task %d is not text", i+1)
		}
	}
	return out, nil
}

func taskNumber(v interface{}) (int, error) {
	switch x := v.(type) {
	case float64:
		return int(x), nil
	case int:
		return x, nil
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return n, nil
		}
	}
	return 0, fmt.Errorf("each update needs the task's number as id")
}

// SelfTest implements types.SelfTester. The tool needs no service.
func (t *TasksTool) SelfTest(_ context.Context, _ *types.SelfTestOptions) *types.SelfTestResult {
	return &types.SelfTestResult{
		Status:       types.SelfTestStatusOK,
		TestedAt:     time.Now(),
		Message:      "Tasks tool is fully functional",
		Capabilities: []string{"set", "update"},
	}
}

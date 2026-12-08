package display

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

// DeviceTool lets the agent act through the user's own devices. What it
// can do is whatever the connected rich clients declared: the gateway
// carries the call and has no knowledge of the tools themselves.
type DeviceTool struct {
	hub *surface.Hub
}

// NewDeviceTool returns the tool, or nil when the surface service is off.
func NewDeviceTool(services *types.ToolServices) types.Tool {
	if services == nil || services.Surface == nil {
		return nil
	}
	return &DeviceTool{hub: services.Surface}
}

var deviceActions = []string{"list", "describe", "call"}

func (t *DeviceTool) Name() string { return "Device" }

func (t *DeviceTool) Description() string {
	text := "Act through the user's own devices (their desktop and phone apps): for example get their attention with a notification. " +
		"The devices declare what they offer, so the set changes without notice: `list` shows it now, `describe` gives a tool's parameters, `call` runs one with `tool` and `args`. " +
		"A call only reaches devices that are connected at that moment. The result says which devices answered and what each did. " +
		"If none is connected the call fails with no_device and nothing was delivered: when the matter cannot wait, reach the user another way (for example the Message tool). " +
		"Use it sparingly and only for what the user would want to be interrupted for."
	if index := surface.ClientToolIndex(); index != "" {
		text += "\nDevice tools known when the gateway started (device names in brackets):\n" + index
	}
	return text
}

func (t *DeviceTool) Parameters() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"action": map[string]interface{}{
				"type":        "string",
				"enum":        deviceActions,
				"description": "list: the tools devices offer. describe: parameters and notes of the tools in `tools` (all when omitted). call: run `tool` with `args`.",
			},
			"tool": map[string]interface{}{
				"type":        "string",
				"description": "The device tool to run (call only).",
			},
			"args": map[string]interface{}{
				"type":        "object",
				"description": "Arguments for the device tool (call only), as `describe` lists them.",
			},
			"tools": map[string]interface{}{
				"type":        "array",
				"items":       map[string]interface{}{"type": "string"},
				"description": "Device tools to describe (describe only).",
			},
		},
		"required": []string{"action"},
	}
}

// objectArg reads an object argument; a model may send it as a JSON string.
func objectArg(args map[string]interface{}, key string) (map[string]interface{}, error) {
	switch v := args[key].(type) {
	case nil:
		return map[string]interface{}{}, nil
	case map[string]interface{}:
		return v, nil
	case string:
		if strings.TrimSpace(v) == "" {
			return map[string]interface{}{}, nil
		}
		var out map[string]interface{}
		if err := json.Unmarshal([]byte(v), &out); err != nil {
			return nil, errors.New(key + " must be an object")
		}
		return out, nil
	default:
		return nil, errors.New(key + " must be an object")
	}
}

func (t *DeviceTool) Execute(ctx context.Context, args map[string]interface{}) (*types.ToolResult, error) {
	action := stringArg(args, "action")
	switch action {
	case "list":
		index := surface.ClientToolIndex()
		if index == "" {
			index = "No device has declared any tools.\n"
		}
		return &types.ToolResult{
			Success: true,
			Content: index + "Whether a device is connected right now is only known by calling a tool.",
			Data:    map[string]interface{}{"tools": surface.ClientToolNames()},
		}, nil

	case "describe":
		return &types.ToolResult{Success: true, Content: surface.DescribeClientTools(stringsArg(args, "tools"))}, nil

	case "call":
		tool := stringArg(args, "tool")
		if tool == "" {
			return failure("missing_parameter", "call needs `tool`").WithParameter("tool", nil).
				WithAvailableValues(surface.ClientToolNames()), nil
		}
		callArgs, err := objectArg(args, "args")
		if err != nil {
			return failure("invalid_parameter", err.Error()), nil
		}
		results, err := t.hub.CallClients(ctx, types.RequestSessionKey(ctx), tool, callArgs)
		if errors.Is(err, surface.ErrNoClient) {
			return failure("no_device",
				"no connected device offers "+tool+" right now, so nothing was delivered",
				"If this cannot wait, reach the user another way, for example the Message tool.",
				"Do not retry in a loop: a device connects when the user opens the app."), nil
		}
		if err != nil {
			return failure("invalid_call", err.Error(),
				"action=describe lists the tool's parameters; nothing was sent."), nil
		}
		return deviceResult(tool, results), nil

	default:
		return types.NewErrorResult("invalid_action", "action must be one of: "+strings.Join(deviceActions, ", ")).
			WithParameter("action", action).
			WithAvailableValues(deviceActions), nil
	}
}

// deviceResult renders the devices' answers. The call succeeded when at
// least one device did what was asked.
func deviceResult(tool string, results []surface.ClientCallResult) *types.ToolResult {
	var done, failed []string
	for _, r := range results {
		if r.OK {
			line := r.Client
			if r.Text != "" {
				line += " (" + r.Text + ")"
			}
			done = append(done, line)
		} else {
			failed = append(failed, r.Client+" ("+r.Error+")")
		}
	}
	data := map[string]interface{}{"tool": tool, "results": results}
	if len(done) == 0 {
		res := failure("device_failed", tool+" was not carried out: "+strings.Join(failed, "; "),
			"If this cannot wait, reach the user another way, for example the Message tool.")
		res.Data = data
		return res
	}
	content := tool + " done on " + strings.Join(done, ", ") + "."
	if len(failed) > 0 {
		content += " Not on " + strings.Join(failed, "; ") + "."
	}
	return &types.ToolResult{Success: true, Content: content, Data: data}
}

func (t *DeviceTool) SelfTest(ctx context.Context, opts *types.SelfTestOptions) *types.SelfTestResult {
	return selfTest(t.hub, "Device", deviceActions)
}

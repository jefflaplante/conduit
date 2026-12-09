package display

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"conduit/internal/policy"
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
		"If none is connected the call fails with no_device and nothing was delivered, unless the tool keeps calls for a device that is away: then the result says `Queued`, meaning the user has not seen it yet. Either way, when the matter cannot wait, reach the user another way (for example the Message tool). " +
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
		callArgs, err := nodeArg(args, "args")
		if err != nil {
			return failure("invalid_parameter", err.Error(), "`args` is an object of the tool's parameters"), nil
		}
		if callArgs == nil {
			callArgs = surface.Node{}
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
// least one device did what was asked, or will: a device that is not
// connected and keeps calls gets it when it next connects. The text keeps
// "done" and "queued" apart, because queued means the user has not seen it.
func deviceResult(tool string, results []surface.ClientCallResult) *types.ToolResult {
	var done, queued, failed []string
	for _, r := range results {
		switch {
		case r.Queued:
			queued = append(queued, r.Client)
		case r.OK:
			line := r.Client
			if r.Text != "" {
				line += " (" + r.Text + ")"
			}
			done = append(done, line)
		default:
			failed = append(failed, r.Client+" ("+r.Error+")")
		}
	}
	data := map[string]interface{}{"tool": tool, "results": results}
	if len(done) == 0 && len(queued) == 0 {
		res := failure("device_failed", tool+" was not carried out: "+strings.Join(failed, "; "),
			"If this cannot wait, reach the user another way, for example the Message tool.")
		res.Data = data
		return res
	}
	var content string
	if len(done) > 0 {
		content = tool + " done on " + strings.Join(done, ", ") + "."
	} else {
		content = tool + " has not happened yet: no device that offers it answered."
	}
	if len(queued) > 0 {
		content += " Queued for " + strings.Join(queued, ", ") + ": kept and delivered when that device next connects, which may be hours away."
		if len(done) == 0 {
			content += " If this cannot wait, also reach the user another way, for example the Message tool."
		}
	}
	if len(failed) > 0 {
		content += " Not on " + strings.Join(failed, "; ") + "."
	}
	return &types.ToolResult{Success: true, Content: content, Data: data}
}

func (t *DeviceTool) SelfTest(ctx context.Context, opts *types.SelfTestOptions) *types.SelfTestResult {
	return selfTest(t.hub, "Device", deviceActions)
}

// DeviceCallClass is the policy class prefix of a device call; the tool
// name follows ("device.call.notify"), so a table entry can cover every
// device tool or one of them.
const DeviceCallClass = "device.call"

var deviceToolName = regexp.MustCompile(`^[a-z][a-z0-9_]{1,31}$`)

// ClassifyActions implements policy.Classifier. A call acts on the owner's
// devices, from any kind of turn (cron, heartbeat and automation tokens
// included), so each one is classified and recorded: "device.call.<tool>",
// with the tool as the target. list and describe act on nothing.
func (t *DeviceTool) ClassifyActions(ctx context.Context, args map[string]interface{}) []policy.Action {
	if stringArg(args, "action") != "call" {
		return nil
	}
	tool := stringArg(args, "tool")
	if !deviceToolName.MatchString(tool) {
		tool = "unknown"
	}
	return []policy.Action{{Class: DeviceCallClass + "." + tool, Target: tool}}
}

//go:build with_unifi

package unifi

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"conduit/internal/approval"
	"conduit/internal/principal"
	"conduit/internal/surface"
	toolargs "conduit/internal/tools/args"
	"conduit/internal/tools/types"
)

// The show action puts a camera in front of the user: a `camera` node on
// the conversation's canvas or on a home tile. The client then fetches the
// picture and the live stream from the gateway by itself (the camera
// relay, config `cameras`); the tool only names the camera.

// showTargets are where show can put a camera.
var showTargets = []string{"chat", "tile"}

func (t *UniFiTool) cameraService() types.CameraService {
	if t.services == nil || t.services.Cameras == nil {
		return nil
	}
	return t.services.Cameras
}

// relayCameras lists the cameras through the camera relay.
func (t *UniFiTool) relayCameras(ctx context.Context, svc types.CameraService) (*types.ToolResult, error) {
	list, err := svc.CameraList(ctx)
	if err != nil {
		return types.NewErrorResult("api_error", fmt.Sprintf("Failed to fetch cameras: %v", err)), nil
	}
	var b strings.Builder
	rows := make([]map[string]interface{}, 0, len(list))
	for _, c := range list {
		state := c.State
		if c.Online {
			state = "online"
		}
		fmt.Fprintf(&b, "- %s (id %s): %s\n", c.Name, c.ID, state)
		rows = append(rows, map[string]interface{}{"name": c.Name, "id": c.ID, "state": c.State, "online": c.Online})
	}
	if len(list) == 0 {
		b.WriteString("No cameras.\n")
	}
	b.WriteString("Show one with action=show (camera = a name or id; target = chat or tile).")
	return &types.ToolResult{
		Success: true,
		Content: b.String(),
		Data:    map[string]interface{}{"cameras": rows, "count": len(rows)},
	}, nil
}

func (t *UniFiTool) showCamera(ctx context.Context, args map[string]interface{}) (*types.ToolResult, error) {
	svc := t.cameraService()
	if svc == nil {
		return types.NewErrorResult("cameras_off",
			"Showing a camera needs the camera relay, which is off").
			WithSuggestions([]string{"The owner enables it in the config: cameras.enabled with cameras.url and cameras.api_key"}), nil
	}
	if st := svc.CameraStatus(); !st.Enabled {
		return types.NewErrorResult("cameras_off", "The camera relay is not running: "+st.Reason), nil
	}
	// Cameras are the owner's: never from a member's or an automation's turn.
	if !principal.IsOwner(ctx) {
		return types.NewErrorResult("forbidden", "cameras can only be shown in the owner's own conversation"), nil
	}
	if t.services.Surface == nil {
		return types.NewErrorResult("no_surface", "no rich client surface is configured, so there is nowhere to show a camera"), nil
	}
	target := toolargs.GetString(args, "target", "chat")
	if target != "chat" && target != "tile" {
		return types.NewErrorResult("invalid_target", fmt.Sprintf("Unknown target: %s", target)).
			WithParameter("target", target).WithAvailableValues(showTargets), nil
	}

	ref := strings.TrimSpace(toolargs.GetString(args, "camera", ""))
	var cam types.CameraInfo
	if ref == "" {
		list, err := svc.CameraList(ctx)
		if err != nil {
			return types.NewErrorResult("api_error", fmt.Sprintf("Failed to fetch cameras: %v", err)), nil
		}
		if len(list) != 1 {
			return types.NewErrorResult("camera_required", "Name the camera to show").
				WithParameter("camera", "").WithAvailableValues(cameraNames(list)), nil
		}
		cam = list[0]
	} else {
		found, err := svc.CameraFind(ctx, ref)
		if err != nil {
			res := types.NewErrorResult("camera_not_found", fmt.Sprintf("Camera '%s': %v", ref, err)).
				WithParameter("camera", ref)
			if list, lerr := svc.CameraList(ctx); lerr == nil {
				res = res.WithAvailableValues(cameraNames(list))
			}
			return res, nil
		}
		cam = found
	}

	node := surface.Node{"type": "camera", "camera": cam.ID, "label": cam.Name}
	if label := strings.TrimSpace(toolargs.GetString(args, "label", "")); label != "" {
		node["label"] = label
	}
	if v, ok := args["refresh_seconds"]; ok && v != nil {
		secs, ok := v.(float64)
		if !ok || secs < surface.CameraRefreshMin || secs > surface.CameraRefreshMax {
			return types.NewErrorResult("invalid_refresh",
				fmt.Sprintf("refresh_seconds must be a number from %d to %d", surface.CameraRefreshMin, surface.CameraRefreshMax)).
				WithParameter("refresh_seconds", fmt.Sprint(v)), nil
		}
		node["refresh_seconds"] = secs
	}

	hub := t.services.Surface
	data := map[string]interface{}{"camera_id": cam.ID, "camera_name": cam.Name, "online": cam.Online, "target": target}
	var content string
	if target == "tile" {
		// The home screen takes the owner in a live turn or one of the
		// gateway's own scheduled turns, as the Widget tool has it.
		origin, ok := approval.OriginFrom(ctx)
		if !ok || !(origin.Interactive || origin.Source == "cron" || origin.Source == "heartbeat") {
			return types.NewErrorResult("forbidden",
				"the home screen can only be changed from the owner's own conversation or a scheduled job"), nil
		}
		id := "camera-" + strings.ToLower(cam.ID)
		if len(id) > 64 {
			id = id[:64]
		}
		res, err := hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{
			ID: id, Title: cam.Name, Slot: "home", Span: 2, Root: node,
		}})
		if err != nil {
			return types.NewErrorResult("invalid_scene", err.Error()), nil
		}
		data["widget_id"], data["rev"], data["delivered"] = id, res.Rev, res.Delivered
		content = fmt.Sprintf("Camera '%s' is on the home screen as tile %s (home rev %d). Remove it with Widget remove.", cam.Name, id, res.Rev)
		for _, w := range res.Warnings {
			content += " Warning: " + w
		}
	} else {
		sessionKey := types.RequestSessionKey(ctx)
		if sessionKey == "" {
			return types.NewErrorResult("no_session", "this call is not bound to a session, so there is no canvas to draw on"), nil
		}
		res, err := hub.Apply(sessionKey, &surface.Op{Op: surface.OpCanvasSet, Canvas: &surface.Canvas{Title: cam.Name, Root: node}})
		if err != nil {
			return types.NewErrorResult("invalid_scene", err.Error()), nil
		}
		data["rev"], data["delivered"] = res.Rev, res.Delivered
		content = fmt.Sprintf("Camera '%s' is on the canvas (rev %d).", cam.Name, res.Rev)
		if !svc.CameraClientAttached(sessionKey) {
			content += " No client that can draw cameras has this conversation open right now, so the user may not see it; say so."
		}
	}
	if !cam.Online {
		content += " The camera is offline at the moment: the client shows that until it reconnects."
	}
	content += " The client fetches the picture itself and opens the live view when the user taps it; there is nothing for you to refresh."
	return &types.ToolResult{Success: true, Content: content, Data: data}, nil
}

func cameraNames(list []types.CameraInfo) []string {
	names := make([]string, 0, len(list))
	for _, c := range list {
		names = append(names, c.Name)
	}
	sort.Strings(names)
	return names
}

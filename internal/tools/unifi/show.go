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

// showViews are what show can put there: the cameras' pictures, or what
// they detected over a day.
var showViews = []string{"picture", "timeline"}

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
	switch view := toolargs.GetString(args, "view", "picture"); view {
	case "picture":
	case "timeline":
		return t.showTimeline(ctx, svc, args, ref, target)
	default:
		return types.NewErrorResult("invalid_view", fmt.Sprintf("Unknown view: %s", view)).
			WithParameter("view", view).WithAvailableValues(showViews), nil
	}
	if strings.EqualFold(ref, "all") || strings.Contains(ref, ",") {
		return t.showWall(ctx, svc, args, ref, target)
	}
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
	if bad := setRefresh(node, args); bad != nil {
		return bad, nil
	}

	data := map[string]interface{}{"camera_id": cam.ID, "camera_name": cam.Name, "online": cam.Online, "target": target}
	id := "camera-" + strings.ToLower(cam.ID)
	if len(id) > 64 {
		id = id[:64]
	}
	content, bad := t.place(ctx, svc, target, placement{id: id, title: cam.Name, what: fmt.Sprintf("Camera '%s'", cam.Name), node: node}, data)
	if bad != nil {
		return bad, nil
	}
	if !cam.Online {
		content += " The camera is offline at the moment: the client shows that until it reconnects."
	}
	content += " The client fetches the picture itself and opens the live view when the user taps it; there is nothing for you to refresh."
	return &types.ToolResult{Success: true, Content: content, Data: data}, nil
}

// setRefresh puts the call's refresh_seconds on a node.
func setRefresh(node surface.Node, args map[string]interface{}) *types.ToolResult {
	v, ok := args["refresh_seconds"]
	if !ok || v == nil {
		return nil
	}
	secs, ok := v.(float64)
	if !ok || secs < surface.CameraRefreshMin || secs > surface.CameraRefreshMax {
		return types.NewErrorResult("invalid_refresh",
			fmt.Sprintf("refresh_seconds must be a number from %d to %d", surface.CameraRefreshMin, surface.CameraRefreshMax)).
			WithParameter("refresh_seconds", fmt.Sprint(v))
	}
	node["refresh_seconds"] = secs
	return nil
}

// showWall shows all cameras, or the ones ref names, as one mosaic
// (surface/camera_wall_node.go).
func (t *UniFiTool) showWall(ctx context.Context, svc types.CameraService, args map[string]interface{}, ref, target string) (*types.ToolResult, error) {
	node := surface.Node{"type": "camera_wall"}
	names, bad := setCameras(ctx, svc, node, ref)
	if bad != nil {
		return bad, nil
	}
	if lead := strings.TrimSpace(toolargs.GetString(args, "lead", "")); lead != "" {
		c, bad := findCamera(ctx, svc, lead)
		if bad != nil {
			return bad, nil
		}
		node["lead"] = c.ID
	}
	if bad := setRefresh(node, args); bad != nil {
		return bad, nil
	}
	data := map[string]interface{}{"cameras": names, "target": target}
	title := strings.TrimSpace(toolargs.GetString(args, "label", ""))
	if title == "" {
		title = "Cameras"
	}
	content, bad := t.place(ctx, svc, target, placement{id: "cameras", title: title, what: "The cameras (" + strings.Join(names, ", ") + ")", node: node}, data)
	if bad != nil {
		return bad, nil
	}
	content += " The client keeps the pictures current itself and opens a camera's live view on a tap; there is nothing for you to refresh."
	return &types.ToolResult{Success: true, Content: content, Data: data}, nil
}

// showTimeline shows what all cameras, or the ones ref names, detected over
// a day (surface/camera_timeline_node.go).
func (t *UniFiTool) showTimeline(ctx context.Context, svc types.CameraService, args map[string]interface{}, ref, target string) (*types.ToolResult, error) {
	node := surface.Node{"type": "camera_timeline"}
	if ref == "" {
		ref = "all"
	}
	names, bad := setCameras(ctx, svc, node, ref)
	if bad != nil {
		return bad, nil
	}
	data := map[string]interface{}{"cameras": names, "target": target, "view": "timeline"}
	title := strings.TrimSpace(toolargs.GetString(args, "label", ""))
	if title == "" {
		title = "Detections"
	}
	content, bad := t.place(ctx, svc, target, placement{id: "camera-timeline", title: title, what: "What the cameras (" + strings.Join(names, ", ") + ") detected", node: node}, data)
	if bad != nil {
		return bad, nil
	}
	content += " The client fetches the detections itself and adds new ones as they come. You do not see them."
	return &types.ToolResult{Success: true, Content: content, Data: data}, nil
}

func findCamera(ctx context.Context, svc types.CameraService, name string) (types.CameraInfo, *types.ToolResult) {
	name = strings.TrimSpace(name)
	c, err := svc.CameraFind(ctx, name)
	if err != nil {
		res := types.NewErrorResult("camera_not_found", fmt.Sprintf("Camera '%s': %v", name, err)).WithParameter("camera", name)
		if list, lerr := svc.CameraList(ctx); lerr == nil {
			res = res.WithAvailableValues(cameraNames(list))
		}
		return c, res
	}
	return c, nil
}

// setCameras puts the cameras ref names ("all", or names separated by
// commas) on a node that takes several, and returns their names.
func setCameras(ctx context.Context, svc types.CameraService, node surface.Node, ref string) ([]string, *types.ToolResult) {
	if strings.EqualFold(ref, "all") {
		return []string{"all"}, nil
	}
	var names []string
	var cams []interface{}
	seen := map[string]bool{}
	for _, name := range strings.Split(ref, ",") {
		if strings.TrimSpace(name) == "" {
			continue
		}
		c, bad := findCamera(ctx, svc, name)
		if bad != nil {
			return nil, bad
		}
		if !seen[c.ID] {
			seen[c.ID] = true
			names = append(names, c.Name)
			cams = append(cams, map[string]interface{}{"camera": c.ID})
		}
	}
	if len(cams) == 0 {
		return nil, types.NewErrorResult("camera_required", "Name the cameras to show").WithParameter("camera", ref)
	}
	node["cameras"] = cams
	return names, nil
}

// placement is a node on its way to the canvas or a home tile.
type placement struct {
	id    string // of the home tile
	title string
	what  string // what is shown, to begin a sentence with
	node  surface.Node
}

// place puts p on the target and says so, adding what it did to data.
func (t *UniFiTool) place(ctx context.Context, svc types.CameraService, target string, p placement, data map[string]interface{}) (string, *types.ToolResult) {
	hub := t.services.Surface
	if target == "tile" {
		// The home screen takes the owner in a live turn or one of the
		// gateway's own scheduled turns, as the Widget tool has it.
		origin, ok := approval.OriginFrom(ctx)
		if !ok || !(origin.Interactive || origin.Source == "cron" || origin.Source == "heartbeat") {
			return "", types.NewErrorResult("forbidden",
				"the home screen can only be changed from the owner's own conversation or a scheduled job")
		}
		res, err := hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{
			ID: p.id, Title: p.title, Slot: "home", Span: 2, Root: p.node,
		}})
		if err != nil {
			return "", types.NewErrorResult("invalid_scene", err.Error())
		}
		data["widget_id"], data["rev"], data["delivered"] = p.id, res.Rev, res.Delivered
		content := fmt.Sprintf("%s: on the home screen as tile %s (home rev %d). Remove it with Widget remove.", p.what, p.id, res.Rev)
		for _, w := range res.Warnings {
			content += " Warning: " + w
		}
		return content, nil
	}
	sessionKey := types.RequestSessionKey(ctx)
	if sessionKey == "" {
		return "", types.NewErrorResult("no_session", "this call is not bound to a session, so there is no canvas to draw on")
	}
	res, err := hub.Apply(sessionKey, &surface.Op{Op: surface.OpCanvasSet, Canvas: &surface.Canvas{Title: p.title, Root: p.node}})
	if err != nil {
		return "", types.NewErrorResult("invalid_scene", err.Error())
	}
	data["rev"], data["delivered"] = res.Rev, res.Delivered
	content := fmt.Sprintf("%s: on the canvas (rev %d).", p.what, res.Rev)
	if !svc.CameraClientAttached(sessionKey) {
		content += " No client that can draw cameras has this conversation open right now, so the user may not see it; say so."
	}
	return content, nil
}

func cameraNames(list []types.CameraInfo) []string {
	names := make([]string, 0, len(list))
	for _, c := range list {
		names = append(names, c.Name)
	}
	sort.Strings(names)
	return names
}

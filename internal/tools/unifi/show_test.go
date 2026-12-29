//go:build with_unifi

package unifi

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"conduit/internal/approval"
	"conduit/internal/principal"
	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

// fakeCameras is the camera relay as the tool sees it.
type fakeCameras struct {
	status   types.CameraStatus
	list     []types.CameraInfo
	attached bool
	err      error
}

func (f *fakeCameras) CameraStatus() types.CameraStatus { return f.status }
func (f *fakeCameras) CameraList(context.Context) ([]types.CameraInfo, error) {
	return f.list, f.err
}
func (f *fakeCameras) CameraFind(_ context.Context, ref string) (types.CameraInfo, error) {
	for _, c := range f.list {
		if c.ID == ref || strings.EqualFold(c.Name, ref) {
			return c, nil
		}
	}
	return types.CameraInfo{}, errors.New("camera not found")
}
func (f *fakeCameras) CameraClientAttached(string) bool { return f.attached }

func showTool(t *testing.T) (*UniFiTool, *fakeCameras, *surface.Hub) {
	t.Helper()
	hub := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	cams := &fakeCameras{
		status: types.CameraStatus{Enabled: true},
		list: []types.CameraInfo{
			{ID: "cam0000000000000000000001", Name: "Front Door", State: "connected", Online: true},
			{ID: "cam0000000000000000000002", Name: "Driveway", State: "disconnected"},
		},
		attached: true,
	}
	return NewUniFiTool(&types.ToolServices{Cameras: cams, Surface: hub}), cams, hub
}

func ownerTurn() context.Context {
	ctx := types.WithRequestContext(context.Background(), "websocket", "owner", "ws_test_session")
	return principal.With(approval.WithInteractiveOrigin(ctx, approval.Origin{Source: "test"}), principal.Owner)
}

func run(t *testing.T, tool *UniFiTool, ctx context.Context, args map[string]interface{}) *types.ToolResult {
	t.Helper()
	res, err := tool.Execute(ctx, args)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestShowPutsACameraNodeOnTheCanvas(t *testing.T) {
	tool, cams, hub := showTool(t)
	res := run(t, tool, ownerTurn(), map[string]interface{}{"action": "show", "camera": "front door", "refresh_seconds": float64(5)})
	if !res.Success {
		t.Fatalf("show failed: %s", res.Content)
	}
	snap, _ := json.Marshal(hub.Store().Snapshot("ws_test_session"))
	for _, want := range []string{`"type":"camera"`, `"camera":"cam0000000000000000000001"`, `"label":"Front Door"`, `"refresh_seconds":5`} {
		if !strings.Contains(string(snap), want) {
			t.Errorf("canvas lacks %s: %s", want, snap)
		}
	}
	if strings.Contains(res.Content, "No client that can draw cameras") {
		t.Errorf("a camera client is attached, yet: %s", res.Content)
	}

	cams.attached = false
	res = run(t, tool, ownerTurn(), map[string]interface{}{"action": "show", "camera": "cam0000000000000000000002", "label": "Cars"})
	if !res.Success || !strings.Contains(res.Content, "No client that can draw cameras") || !strings.Contains(res.Content, "offline") {
		t.Fatalf("offline camera, no client: %s", res.Content)
	}
	snap, _ = json.Marshal(hub.Store().Snapshot("ws_test_session"))
	if !strings.Contains(string(snap), `"label":"Cars"`) {
		t.Errorf("label not applied: %s", snap)
	}
}

func TestShowAsAHomeTile(t *testing.T) {
	tool, _, hub := showTool(t)
	res := run(t, tool, ownerTurn(), map[string]interface{}{"action": "show", "camera": "Front Door", "target": "tile"})
	if !res.Success || res.Data["widget_id"] != "camera-cam0000000000000000000001" {
		t.Fatalf("tile: %v %s", res.Data, res.Content)
	}
	op, err := hub.HomeSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	home, _ := json.Marshal(op)
	if !strings.Contains(string(home), `"type":"camera"`) || !strings.Contains(string(home), `"camera-cam0000000000000000000001"`) {
		t.Fatalf("home screen lacks the tile: %s", home)
	}
	// A wake or an automation token never changes the home screen.
	wake := principal.With(approval.WithNonInteractive(types.WithRequestContext(context.Background(), "websocket", "owner", "s"), "wake"), principal.Owner)
	if res = run(t, tool, wake, map[string]interface{}{"action": "show", "camera": "Front Door", "target": "tile"}); res.Success {
		t.Fatal("a non-interactive wake put a home tile")
	}
}

func TestShowSeveralCamerasAsOneTile(t *testing.T) {
	tool, _, hub := showTool(t)
	res := run(t, tool, ownerTurn(), map[string]interface{}{"action": "show", "camera": "all", "target": "tile"})
	if !res.Success || res.Data["widget_id"] != "cameras" {
		t.Fatalf("all: %v %s", res.Data, res.Content)
	}
	op, err := hub.HomeSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if home, _ := json.Marshal(op); !strings.Contains(string(home), `"type":"camera_wall"`) || strings.Contains(string(home), `"cameras":[`) {
		t.Fatalf("home = %s", home)
	}
	res = run(t, tool, ownerTurn(), map[string]interface{}{"action": "show", "camera": "Driveway, front door", "lead": "Front Door"})
	snap, _ := json.Marshal(hub.Store().Snapshot("ws_test_session"))
	if !res.Success || !strings.Contains(string(snap), `"lead":"cam0000000000000000000001"`) || !strings.Contains(string(snap), `{"camera":"cam0000000000000000000002"}`) {
		t.Fatalf("list: %s\n%s", res.Content, snap)
	}
	if res = run(t, tool, ownerTurn(), map[string]interface{}{"action": "show", "camera": "Driveway, Garage"}); res.Success || !strings.Contains(res.Content+res.Error, "Garage") {
		t.Fatalf("an unknown camera in the list: %s", res.Content)
	}
}

func TestShowTheTimeline(t *testing.T) {
	tool, _, hub := showTool(t)
	res := run(t, tool, ownerTurn(), map[string]interface{}{"action": "show", "view": "timeline"})
	snap, _ := json.Marshal(hub.Store().Snapshot("ws_test_session"))
	if !res.Success || !strings.Contains(string(snap), `"type":"camera_timeline"`) || strings.Contains(string(snap), `"cameras"`) {
		t.Fatalf("every camera: %s %s", res.Content, snap)
	}
	res = run(t, tool, ownerTurn(), map[string]interface{}{"action": "show", "view": "timeline", "camera": "driveway"})
	snap, _ = json.Marshal(hub.Store().Snapshot("ws_test_session"))
	if !res.Success || !strings.Contains(string(snap), `"camera":"cam0000000000000000000002"`) {
		t.Fatalf("one camera: %s %s", res.Content, snap)
	}
	if res = run(t, tool, ownerTurn(), map[string]interface{}{"action": "show", "view": "film"}); res.Success {
		t.Fatal("an unknown view was shown")
	}
}

func TestShowRefusals(t *testing.T) {
	tool, cams, _ := showTool(t)
	member, err := principal.Member("m_kid")
	if err != nil {
		t.Fatal(err)
	}
	memberCtx := principal.With(approval.WithInteractiveOrigin(
		types.WithRequestContext(context.Background(), "websocket", "kid", "ws_kid"), approval.Origin{Source: "test"}), member)
	for name, tc := range map[string]struct {
		ctx  context.Context
		args map[string]interface{}
		want string
	}{
		"member":         {memberCtx, map[string]interface{}{"action": "show", "camera": "Front Door"}, "owner's own conversation"},
		"no principal":   {types.WithRequestContext(context.Background(), "x", "y", "z"), map[string]interface{}{"action": "show", "camera": "Front Door"}, "owner's own conversation"},
		"unknown camera": {ownerTurn(), map[string]interface{}{"action": "show", "camera": "Garage"}, "Garage"},
		"no camera":      {ownerTurn(), map[string]interface{}{"action": "show"}, "Name the camera"},
		"bad target":     {ownerTurn(), map[string]interface{}{"action": "show", "camera": "Front Door", "target": "wall"}, "Unknown target"},
		"bad refresh":    {ownerTurn(), map[string]interface{}{"action": "show", "camera": "Front Door", "refresh_seconds": float64(1)}, "refresh_seconds"},
		"no session":     {principal.With(approval.WithInteractiveOrigin(context.Background(), approval.Origin{Source: "test"}), principal.Owner), map[string]interface{}{"action": "show", "camera": "Front Door"}, "not bound to a session"},
	} {
		res := run(t, tool, tc.ctx, tc.args)
		if res.Success || !strings.Contains(res.Content+res.Error, tc.want) {
			t.Errorf("%s: success=%v %q, want a refusal naming %q", name, res.Success, res.Content, tc.want)
		}
	}

	cams.status = types.CameraStatus{Reason: "cameras are off (config cameras.enabled)"}
	if res := run(t, tool, ownerTurn(), map[string]interface{}{"action": "show", "camera": "Front Door"}); res.Success {
		t.Fatal("show worked with the relay off")
	}
	if res := run(t, NewUniFiTool(&types.ToolServices{}), ownerTurn(), map[string]interface{}{"action": "show"}); res.Success {
		t.Fatal("show worked without a camera service")
	}
}

func TestCamerasActionUsesTheRelay(t *testing.T) {
	tool, _, _ := showTool(t)
	res := run(t, tool, ownerTurn(), map[string]interface{}{"action": "cameras"})
	if !res.Success || !strings.Contains(res.Content, "Front Door (id cam0000000000000000000001): online") ||
		!strings.Contains(res.Content, "Driveway (id cam0000000000000000000002): disconnected") {
		t.Fatalf("cameras = %s", res.Content)
	}
}

func TestSelfTestReportsTheRelay(t *testing.T) {
	t.Setenv("UNVR_URL", "")
	t.Setenv("UNVR_API_KEY", "")
	tool, cams, _ := showTool(t)
	res := tool.SelfTest(context.Background(), &types.SelfTestOptions{IncludeExamples: true, CheckDependencies: true})
	if res.Status != types.SelfTestStatusDegraded {
		t.Fatalf("relay on, no env credentials: status = %s (%s), want degraded", res.Status, res.Message)
	}
	if !contains(res.Capabilities, "show") || !contains(res.Capabilities, "cameras") || contains(res.UnavailableCapabilities, "show") {
		t.Fatalf("capabilities = %v / %v", res.Capabilities, res.UnavailableCapabilities)
	}
	if len(res.Examples) == 0 {
		t.Fatal("no show example")
	}
	cams.err = errors.New("the camera system did not answer")
	res = tool.SelfTest(context.Background(), &types.SelfTestOptions{CheckDependencies: true})
	if contains(res.Capabilities, "show") || !contains(res.UnavailableCapabilities, "show") {
		t.Fatalf("unreachable NVR: capabilities = %v / %v", res.Capabilities, res.UnavailableCapabilities)
	}
	res = NewUniFiTool(nil).SelfTest(context.Background(), nil)
	if res.Status != types.SelfTestStatusFailed || !contains(res.UnavailableCapabilities, "show") {
		t.Fatalf("nothing configured: %s %v", res.Status, res.UnavailableCapabilities)
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

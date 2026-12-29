//go:build with_unifi

package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"conduit/internal/auth"
	"conduit/internal/camera/cameratest"
	"conduit/internal/hoststat"
	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// A client that declared cameras.wall.v1 is sent the wall as stored; any
// other a grid of camera nodes with the names of the last camera list.
func TestCameraWallForOlderClients(t *testing.T) {
	gw, _ := cameraGateway(t)
	if _, err := gw.cameras.Cameras(t.Context()); err != nil {
		t.Fatal(err)
	}
	ph := newPagesHarness(t)
	ph.gw.cameras = gw.cameras
	older, wall := ph.connect("older", true), ph.connect("wall", true)
	ph.gw.handleClientHello(wall, &protocol.ClientHello{Client: "test", Capabilities: []string{protocol.CapabilitySurfaceV1, protocol.CapabilityCamerasWallV1}})
	if !hasCapability(ph.gw.gatewayInfo(wall).Supports, protocol.CapabilityCamerasWallV1) {
		t.Error("gateway_info does not offer cameras.wall.v1")
	}
	wall.setHomeCapable(true)
	if _, err := ph.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "cameras", Title: "Cameras",
		Root: surface.Node{"type": "camera_wall"}}}); err != nil {
		t.Fatal(err)
	}
	if f := lastFrame(t, wall); !strings.Contains(f, `"camera_wall"`) {
		t.Errorf("wall client: %s", f)
	}
	if f := lastFrame(t, older); strings.Contains(f, `"camera_wall"`) || !strings.Contains(f, `"Front Door"`) || !strings.Contains(f, `"grid"`) {
		t.Errorf("older client: %s", f)
	}
}

// A client that asks with stale=1 keeps the last picture, with its age and
// the reason; an older one is told what it was always told.
func TestCameraLastPicture(t *testing.T) {
	gw, nvr := cameraGateway(t)
	owner, err := auth.NewTokenStorage(gw.sessions.DB(), "test-secret").CreateToken(auth.CreateTokenRequest{ClientName: "aegis-test"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gw.buildHTTPServer().Handler)
	defer srv.Close()
	path := "/api/cameras/" + testCam + "/snapshot?stale=1"
	status, h, _ := cameraGet(t, srv.URL, path+"&width=320", owner.Token)
	taken, _ := strconv.ParseInt(h.Get("X-Camera-Captured-At"), 10, 64)
	if status != http.StatusOK || h.Get("X-Camera-State") != "ok" || time.Since(time.UnixMilli(taken)) > time.Minute || h.Get("X-Camera-Age") == "" {
		t.Fatalf("picture = %d %v", status, h)
	}
	nvr.SetFault(testCam, cameratest.Fault{Status: 500})
	nvr.SetOnline(testCam, false)
	time.Sleep(3100 * time.Millisecond) // the picture and the list get old
	deadline := time.Now().Add(15 * time.Second)
	for h.Get("X-Camera-State") != "offline" && time.Now().Before(deadline) {
		if status, h, _ = cameraGet(t, srv.URL, path, owner.Token); status != http.StatusOK {
			t.Fatalf("the last picture is gone: %d", status)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if h.Get("X-Camera-State") != "offline" {
		t.Fatalf("state = %q, want offline", h.Get("X-Camera-State"))
	}
	status, h, _ = cameraGet(t, srv.URL, "/api/cameras/"+testCam+"/snapshot", owner.Token)
	if status != http.StatusConflict || h.Get("X-Camera-State") != "offline" {
		t.Fatalf("older client = %d %v, want 409", status, h)
	}
	_, _, body := cameraGet(t, srv.URL, "/api/cameras?stale=1", owner.Token)
	var list struct {
		Console struct {
			OK bool `json:"ok"`
		} `json:"console"`
	}
	if json.Unmarshal(body, &list) != nil || !list.Console.OK {
		t.Fatalf("list = %s", body)
	}

	check, ok := gw.camerasCheck()
	if !ok || check.Name != "cameras" || check.State != hoststat.Warn || !strings.Contains(check.Detail, "1 online, 1 offline") ||
		strings.Contains(check.Detail, "Front") || strings.Contains(check.Detail, "cam0") {
		t.Fatalf("status check = %+v", check)
	}
}

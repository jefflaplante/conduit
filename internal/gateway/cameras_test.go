//go:build with_unifi

package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"conduit/internal/auth"
	"conduit/internal/camera"
	"conduit/internal/camera/cameratest"
	"conduit/internal/protocol"
)

const testCam = "cam0000000000000000000001"

// cameraGateway is a test gateway with the relay pointed at a fake NVR.
func cameraGateway(t *testing.T) (*Gateway, *cameratest.NVR) {
	t.Helper()
	nvr, err := cameratest.Start(cameratest.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nvr.Close)
	gw, _ := createTestGatewayWithDiagnosticsConfig(t, true, nil)
	gw.search = &SearchService{}
	svc, err := camera.New(camera.Options{URL: nvr.URL, APIKey: nvr.APIKey, InsecureTLS: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	gw.cameras = svc
	return gw, nvr
}

func cameraGet(t *testing.T, base, path, token string) (int, http.Header, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, base+path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, body
}

func TestCameraRoutesServeOwnerTokens(t *testing.T) {
	gw, nvr := cameraGateway(t)
	store := auth.NewTokenStorage(gw.sessions.DB(), "test-secret")
	owner, err := store.CreateToken(auth.CreateTokenRequest{ClientName: "aegis-test"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gw.buildHTTPServer().Handler)
	defer srv.Close()

	status, _, body := cameraGet(t, srv.URL, "/api/cameras", owner.Token)
	if status != http.StatusOK {
		t.Fatalf("list = %d %s", status, body)
	}
	var list struct {
		Cameras []camera.Camera `json:"cameras"`
	}
	if err := json.Unmarshal(body, &list); err != nil || len(list.Cameras) != 2 {
		t.Fatalf("list body = %s (%v)", body, err)
	}
	if strings.Contains(string(body), "127.0.0.1") || strings.Contains(string(body), nvr.APIKey) {
		t.Fatalf("the list names the NVR: %s", body)
	}

	status, hdr, body := cameraGet(t, srv.URL, "/api/cameras/"+testCam+"/snapshot", owner.Token)
	if status != http.StatusOK || hdr.Get("Content-Type") != "image/jpeg" || hdr.Get("Cache-Control") != "no-store" {
		t.Fatalf("snapshot = %d %v", status, hdr)
	}
	if len(body) < 3 || body[0] != 0xFF || body[1] != 0xD8 {
		t.Fatal("snapshot body is not a JPEG")
	}

	status, _, body = cameraGet(t, srv.URL, "/api/cameras/"+testCam+"/live/index.m3u8", owner.Token)
	if status != http.StatusOK || !strings.HasPrefix(string(body), "#EXTM3U") {
		t.Fatalf("live playlist = %d %q", status, body)
	}
	if gw.cameras.ActiveStreams() != 1 {
		t.Fatalf("active streams = %d, want 1", gw.cameras.ActiveStreams())
	}

	for path, want := range map[string]int{
		"/api/cameras/cam9999999999999999999999/snapshot": http.StatusNotFound,
		"/api/cameras/bad%20id/snapshot":                  http.StatusNotFound,
		"/api/cameras/" + testCam:                         http.StatusNotFound,
		"/api/cameras/" + testCam + "/live":               http.StatusNotFound,
		"/api/cameras/" + testCam + "/live/a/b":           http.StatusNotFound,
	} {
		if status, _, _ = cameraGet(t, srv.URL, path, owner.Token); status != want {
			t.Errorf("GET %s = %d, want %d", path, status, want)
		}
	}
	nvr.SetOnline("cam0000000000000000000002", false)
	if status, _, body = cameraGet(t, srv.URL, "/api/cameras/cam0000000000000000000002/snapshot", owner.Token); status != http.StatusConflict {
		t.Errorf("offline snapshot = %d %s, want 409", status, body)
	}

	// The gateway's shutdown ends the relays.
	gw.stopCameras()
	if gw.cameras.ActiveStreams() != 0 {
		t.Fatal("a relay outlived stopCameras")
	}
}

// Cameras are security devices: only owner tokens reach them.
func TestCameraRoutesRefuseEveryoneElse(t *testing.T) {
	gw, nvr := cameraGateway(t)
	store := auth.NewTokenStorage(gw.sessions.DB(), "test-secret")
	bot, err := store.CreateToken(auth.CreateTokenRequest{
		ClientName: "bot", Metadata: map[string]string{auth.MetadataKeyRole: auth.RoleAutomation},
	})
	if err != nil {
		t.Fatal(err)
	}
	member, err := store.CreateToken(auth.CreateTokenRequest{
		ClientName: "kid-phone", Metadata: map[string]string{auth.MetadataKeyRole: auth.RoleMember, auth.MetadataKeyPrincipal: "m_kid"},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gw.buildHTTPServer().Handler)
	defer srv.Close()

	paths := []string{
		"/api/cameras",
		"/api/cameras/" + testCam + "/snapshot",
		"/api/cameras/" + testCam + "/live/index.m3u8",
	}
	for _, path := range paths {
		for name, token := range map[string]string{"automation": bot.Token, "member": member.Token} {
			if status, _, _ := cameraGet(t, srv.URL, path, token); status != http.StatusForbidden {
				t.Errorf("%s GET %s = %d, want 403", name, path, status)
			}
		}
		if status, _, _ := cameraGet(t, srv.URL, path, ""); status != http.StatusUnauthorized {
			t.Errorf("no token GET %s = %d, want 401", path, status)
		}
		// A token in the address is not a token: HLS players must send the header.
		if status, _, _ := cameraGet(t, srv.URL, path+"?token="+bot.Token, ""); status != http.StatusUnauthorized {
			t.Errorf("query token GET %s = %d, want 401", path, status)
		}
	}
	if nvr.Snapshots.Load() != 0 || nvr.Plays.Load() != 0 {
		t.Fatal("a refused request reached the NVR")
	}
}

func TestCameraRoutesWhenTheRelayIsOff(t *testing.T) {
	gw, _ := createTestGatewayWithDiagnosticsConfig(t, true, nil)
	gw.search = &SearchService{}
	store := auth.NewTokenStorage(gw.sessions.DB(), "test-secret")
	owner, err := store.CreateToken(auth.CreateTokenRequest{ClientName: "aegis-test"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gw.buildHTTPServer().Handler)
	defer srv.Close()
	if status, _, body := cameraGet(t, srv.URL, "/api/cameras", owner.Token); status != http.StatusServiceUnavailable {
		t.Fatalf("relay off = %d %s, want 503", status, body)
	}
	if st := gw.CameraStatus(); st.Enabled || st.Reason == "" {
		t.Fatalf("status = %+v, want off with a reason", st)
	}
	if _, err := gw.CameraList(t.Context()); err == nil {
		t.Fatal("CameraList with the relay off returned no error")
	}
}

// cameras.v1: the owner's surface clients, only while the relay is on; and
// gateway_info offers it under the same conditions.
func TestCamerasCapability(t *testing.T) {
	gw, _ := cameraGateway(t)
	h := newListHarness(t)
	h.gw.cameras = gw.cameras
	hello := func(c *Client, caps ...string) {
		h.gw.handleClientHello(c, &protocol.ClientHello{Client: "aegis-test", Capabilities: caps})
	}
	has := func(c *Client) bool {
		return hasCapability(h.gw.gatewayInfo(c).Supports, protocol.CapabilityCamerasV1)
	}
	owner := newTestWSClient("owner")
	hello(owner, protocol.CapabilitySurfaceV1, protocol.CapabilityCamerasV1)
	if !owner.CamerasCapable() || !has(owner) {
		t.Fatal("the owner's client is not camera capable or not offered cameras.v1")
	}
	old := newTestWSClient("old")
	hello(old, protocol.CapabilitySurfaceV1)
	if old.CamerasCapable() {
		t.Fatal("a client that did not declare cameras.v1 is camera capable")
	}
	guest := newTestWSClient("guest")
	guest.Owner = false
	hello(guest, protocol.CapabilitySurfaceV1, protocol.CapabilityCamerasV1)
	if guest.CamerasCapable() || has(guest) {
		t.Fatal("a non-owner connection is camera capable or offered cameras.v1")
	}
	noSurface := newTestWSClient("plain")
	hello(noSurface, protocol.CapabilityCamerasV1)
	if noSurface.CamerasCapable() {
		t.Fatal("a client without the surface is camera capable")
	}

	h.gw.cameras = nil
	hello(owner, protocol.CapabilitySurfaceV1, protocol.CapabilityCamerasV1)
	if owner.CamerasCapable() || has(owner) {
		t.Fatal("cameras.v1 honoured or offered with the relay off")
	}
}

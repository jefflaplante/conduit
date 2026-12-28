//go:build with_unifi

package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"conduit/internal/auth"
	"conduit/internal/camera"
	"conduit/internal/camera/cameratest"
	"conduit/internal/members"
	"conduit/internal/protocol"
	"conduit/internal/surface"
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
	// The camera list says so, and is not asked for again within seconds.
	for end := time.Now().Add(8 * time.Second); status != http.StatusConflict && time.Now().Before(end); {
		status, _, body = cameraGet(t, srv.URL, "/api/cameras/cam0000000000000000000002/snapshot", owner.Token)
	}
	if status != http.StatusConflict {
		t.Errorf("offline snapshot = %d %s, want 409", status, body)
	}

	// The gateway's shutdown ends the relays.
	gw.stopCameras()
	if gw.cameras.ActiveStreams() != 0 {
		t.Fatal("a relay outlived stopCameras")
	}
}

// Cameras are security devices: automation tokens and members without the
// cameras switch never reach them.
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
	// A member is offered cameras.v1 exactly while their switch is on; the
	// agent's side (CamerasCapable) stays the owner's.
	root := enableTestMembers(t, h.gw, "m_kid")
	kid := newMemberWSClient("kid", "m_kid")
	hello(kid, protocol.CapabilitySurfaceV1, protocol.CapabilityCamerasV1)
	if kid.CamerasCapable() || has(kid) {
		t.Fatal("a member without the switch is offered cameras.v1")
	}
	if err := setMemberCameras(t, root, "m_kid", true); err != nil {
		t.Fatal(err)
	}
	if kid.CamerasCapable() || !has(kid) {
		t.Fatal("a member with the switch is not offered cameras.v1, or is camera capable for the agent")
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

// setMemberCameras rewrites the registry as `conduit member set --cameras`
// in another process would.
func setMemberCameras(t *testing.T, root, id string, on bool) error {
	t.Helper()
	f, err := members.Load(members.Path(root))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetCameras(id, on); err != nil {
		return err
	}
	if err := members.Save(members.Path(root), f); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Duration(time.Now().UnixNano()%1000+5) * time.Second)
	_ = os.Chtimes(members.Path(root), future, future)
	return nil
}

func memberToken(t *testing.T, gw *Gateway, client, id string) string {
	t.Helper()
	tok, err := auth.NewTokenStorage(gw.sessions.DB(), "test-secret").CreateToken(auth.CreateTokenRequest{
		ClientName: client, Metadata: map[string]string{auth.MetadataKeyRole: auth.RoleMember, auth.MetadataKeyPrincipal: id},
	})
	if err != nil {
		t.Fatal(err)
	}
	return tok.Token
}

// A member sees cameras exactly while their switch is on, and the switch
// is read on every request: a live view already open is refused its next
// file.
func TestCameraRoutesFollowTheMemberSwitch(t *testing.T) {
	gw, _ := cameraGateway(t)
	root := enableTestMembers(t, gw, "m_kid", "m_other")
	kid, other := memberToken(t, gw, "kid-phone", "m_kid"), memberToken(t, gw, "other-phone", "m_other")
	srv := httptest.NewServer(gw.buildHTTPServer().Handler)
	defer srv.Close()
	live := "/api/cameras/" + testCam + "/live/index.m3u8"

	if status, _, _ := cameraGet(t, srv.URL, "/api/cameras", kid); status != http.StatusForbidden {
		t.Fatalf("list before the switch = %d, want 403", status)
	}
	if err := setMemberCameras(t, root, "m_kid", true); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/cameras", "/api/cameras/" + testCam + "/snapshot", live} {
		if status, _, body := cameraGet(t, srv.URL, path, kid); status != http.StatusOK {
			t.Fatalf("member with cameras on: GET %s = %d %s", path, status, body)
		}
		if status, _, _ := cameraGet(t, srv.URL, path, other); status != http.StatusForbidden {
			t.Fatalf("another member: GET %s = %d, want 403", path, status)
		}
	}

	if err := setMemberCameras(t, root, "m_kid", false); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/cameras/" + testCam + "/snapshot", live} {
		if status, _, _ := cameraGet(t, srv.URL, path, kid); status != http.StatusForbidden {
			t.Fatalf("after the switch went off: GET %s = %d, want 403", path, status)
		}
	}

	// On again, then disabled: refused like any other member request.
	if err := setMemberCameras(t, root, "m_kid", true); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := cameraGet(t, srv.URL, live, kid); status != http.StatusOK {
		t.Fatalf("switch back on = %d", status)
	}
	setMemberDisabled(t, root, "m_kid")
	if status, _, _ := cameraGet(t, srv.URL, live, kid); status == http.StatusOK {
		t.Fatal("a disabled member still watches")
	}

	raw, err := os.ReadFile(root + "/logs/principals.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	log := string(raw)
	if !strings.Contains(log, `"event":"camera"`) || !strings.Contains(log, `"reason":"ok"`) || !strings.Contains(log, `"reason":"off"`) {
		t.Fatalf("audit log lacks the camera lines:\n%s", log)
	}
}

// A guest never gets the switch, in the registry or at the gate.
func TestGuestsNeverSeeCameras(t *testing.T) {
	gw, _ := cameraGateway(t)
	root := t.TempDir()
	exp := time.Now().Add(time.Hour)
	f := &members.File{}
	if _, err := f.Add("m_guest", "Guest", members.KindGuest, time.Now(), &exp); err != nil {
		t.Fatal(err)
	}
	if err := f.SetCameras("m_guest", true); err == nil {
		t.Fatal("SetCameras accepted a guest")
	}
	f.Members[0].Limits.Cameras = true // a hand-edited file
	if err := members.Save(members.Path(root), f); err != nil {
		t.Fatal(err)
	}
	gw.members = members.NewStore(root)
	srv := httptest.NewServer(gw.buildHTTPServer().Handler)
	defer srv.Close()
	if status, _, _ := cameraGet(t, srv.URL, "/api/cameras", memberToken(t, gw, "guest-phone", "m_guest")); status != http.StatusForbidden {
		t.Fatalf("guest list = %d, want 403", status)
	}
}

// Members leave the owner a stream: with a cap of two, a member starts
// one and is told the streams are in use for a second camera, which the
// owner can still open.
func TestMembersLeaveTheOwnerAStream(t *testing.T) {
	nvr, err := cameratest.Start(cameratest.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nvr.Close)
	gw, _ := createTestGatewayWithDiagnosticsConfig(t, true, nil)
	gw.search = &SearchService{}
	svc, err := camera.New(camera.Options{URL: nvr.URL, APIKey: nvr.APIKey, InsecureTLS: true, MaxStreams: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	gw.cameras = svc
	root := enableTestMembers(t, gw, "m_kid")
	if err := setMemberCameras(t, root, "m_kid", true); err != nil {
		t.Fatal(err)
	}
	kid := memberToken(t, gw, "kid-phone", "m_kid")
	owner, err := auth.NewTokenStorage(gw.sessions.DB(), "test-secret").CreateToken(auth.CreateTokenRequest{ClientName: "aegis-test"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gw.buildHTTPServer().Handler)
	defer srv.Close()
	const cam2 = "cam0000000000000000000002"

	if status, _, body := cameraGet(t, srv.URL, "/api/cameras/"+testCam+"/live/index.m3u8", kid); status != http.StatusOK {
		t.Fatalf("member's first stream = %d %s", status, body)
	}
	status, hdr, _ := cameraGet(t, srv.URL, "/api/cameras/"+cam2+"/live/index.m3u8", kid)
	if status != http.StatusServiceUnavailable || hdr.Get("Retry-After") == "" {
		t.Fatalf("member's second stream = %d (Retry-After %q), want 503 busy", status, hdr.Get("Retry-After"))
	}
	if status, _, body := cameraGet(t, srv.URL, "/api/cameras/"+cam2+"/live/index.m3u8", owner.Token); status != http.StatusOK {
		t.Fatalf("owner's stream = %d %s", status, body)
	}
	if status, _, _ := cameraGet(t, srv.URL, "/api/cameras/"+testCam+"/live/high/index.m3u8", kid); status != http.StatusServiceUnavailable {
		t.Fatalf("member's better quality at the cap = %d, want 503", status)
	}
	// Both run now: the member may join the one the owner started.
	if status, _, _ := cameraGet(t, srv.URL, "/api/cameras/"+cam2+"/live/index.m3u8", kid); status != http.StatusOK {
		t.Fatalf("member joining a running stream = %d", status)
	}
}

// A camera on a tile the owner shares is drawn for a member with the
// cameras switch and is "Unavailable" without it, and the member's home
// screen is sent again when the switch changes.
func TestMemberHomeCameraTilesFollowTheSwitch(t *testing.T) {
	cam, _ := cameraGateway(t)
	ph := newPagesHarness(t)
	wireMemberHome(ph)
	ph.gw.cameras = cam.cameras
	root := enableTestMembers(t, ph.gw, "m_kid")
	setMemberHome(t, root, "m_kid", true, nil)
	if _, err := ph.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "door", Title: "Front door",
		Root: surface.Node{"type": "camera", "camera": testCam, "label": "Front door"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := ph.hub.ShareHome("door", true); err != nil {
		t.Fatal(err)
	}
	kid := memberHomeClient(ph.gw, "kid-conn", "m_kid", true)
	ph.gw.sendGatewayInfo(kid)
	lastHome := func() string {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		last := ""
		for time.Now().Before(deadline) {
			for _, f := range frames(kid) {
				if strings.Contains(f, `"surface_op"`) && strings.Contains(f, `"scope":"home"`) {
					last = f
				}
			}
			if last != "" {
				return last
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("no home frame was sent")
		return ""
	}

	ph.gw.sendMemberHome(kid)
	if home := lastHome(); strings.Contains(home, testCam) || !strings.Contains(home, surface.UnavailableText) {
		t.Fatalf("without the switch the home names the camera: %s", home)
	}
	if err := setMemberCameras(t, root, "m_kid", true); err != nil {
		t.Fatal(err)
	}
	ph.gw.resendGatewayInfo(kid)
	if home := lastHome(); !strings.Contains(home, `"type":"camera"`) || !strings.Contains(home, testCam) {
		t.Fatalf("with the switch the home lacks the camera: %s", home)
	}
	if err := setMemberCameras(t, root, "m_kid", false); err != nil {
		t.Fatal(err)
	}
	ph.gw.resendGatewayInfo(kid)
	if home := lastHome(); strings.Contains(home, testCam) || !strings.Contains(home, surface.UnavailableText) {
		t.Fatalf("after the switch went off the home still names the camera: %s", home)
	}
}

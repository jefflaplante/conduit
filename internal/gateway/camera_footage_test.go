//go:build with_unifi

package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/auth"
	"conduit/internal/camera"
	"conduit/internal/camera/cameratest"
	"conduit/internal/hoststat"
	"conduit/internal/protocol"
)

func footageGateway(t *testing.T) *Gateway {
	t.Helper()
	gw, nvr := cameraGateway(t)
	nvr.SetFootage(cameratest.Footage{Username: "viewer", Password: "synthetic-word", Recording: &cameratest.Recording{}})
	svc, err := camera.New(camera.Options{URL: nvr.URL, APIKey: nvr.APIKey, InsecureTLS: true, Username: "viewer", Password: "synthetic-word"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	gw.cameras = svc
	startDetections(t, gw)
	return gw
}

func send(t *testing.T, method, url, token, body string) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

func TestFootageRoutes(t *testing.T) {
	gw := footageGateway(t)
	owner, err := auth.NewTokenStorage(gw.sessions.DB(), "test-secret").CreateToken(auth.CreateTokenRequest{ClientName: "aegis-test"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gw.buildHTTPServer().Handler)
	defer srv.Close()
	status, _, body := cameraGet(t, srv.URL, footagePath, owner.Token)
	var list footageList
	if status != 200 || json.Unmarshal(body, &list) != nil || list.State != "ok" || len(list.Cameras) == 0 || list.Cameras[0].From == 0 {
		t.Fatalf("list = %d %s", status, body)
	}
	at := time.Now().Add(-time.Hour).UnixMilli()
	base := "/api/cameras/" + testCam + "/footage"
	code, body := send(t, http.MethodPost, srv.URL+base+"/play", owner.Token, fmt.Sprintf(`{"at":%d,"quality":"high","client":"a"}`, at))
	var info camera.PlayInfo
	if code != 200 || json.Unmarshal(body, &info) != nil || info.Start != at {
		t.Fatalf("play = %d %s", code, body)
	}
	stream := base + "/play/" + info.Session
	status, h, body := cameraGet(t, srv.URL, stream+"/index.m3u8", owner.Token)
	if status != 200 || !strings.Contains(h.Get("Content-Type"), "mpegurl") || !bytes.Contains(body, []byte("seg0.m4s")) {
		t.Fatalf("playlist = %d %s", status, body)
	}
	for file, want := range map[string]int{"init0.mp4": 200, "seg0.m4s": 200, "seg99999.m4s": 404, "seg-1.m4s": 404, "x": 404} {
		if status, _, _ := cameraGet(t, srv.URL, stream+"/"+file, owner.Token); status != want {
			t.Errorf("%s = %d, want %d", file, status, want)
		}
	}
	if code, _ := send(t, http.MethodDelete, srv.URL+stream, owner.Token, ""); code != 204 {
		t.Errorf("stop = %d", code)
	}
	if status, _, _ := cameraGet(t, srv.URL, stream+"/index.m3u8", owner.Token); status != http.StatusGone {
		t.Errorf("after the stop = %d", status)
	}
	if status, h, _ := cameraGet(t, srv.URL, fmt.Sprintf("%s/still?at=%d&width=320", base, at), owner.Token); status != 200 || h.Get("Content-Type") != "image/jpeg" || h.Get(cameraTakenHeader) == "" {
		t.Errorf("still = %d", status)
	}
	if status, h, body := cameraGet(t, srv.URL, fmt.Sprintf("%s/clip?from=%d&to=%d", base, at, at+20_000), owner.Token); status != 200 || h.Get("Content-Type") != "video/mp4" || len(body) < 1000 {
		t.Errorf("clip = %d, %d bytes", status, len(body))
	}
	for path, want := range map[string]int{"/still": 400, "/still?at=x": 400, "/clip?from=5&to=2": 400, fmt.Sprintf("/clip?from=%d&to=%d", at, at+400_000): 400,
		"/play": 405, "/other": 404, "": 404, fmt.Sprintf("/still?at=%d", time.Now().UnixMilli()): http.StatusTooEarly} {
		if status, _, body := cameraGet(t, srv.URL, base+path, owner.Token); status != want {
			t.Errorf("GET %s = %d %s, want %d", path, status, body, want)
		}
	}
	for _, body := range []string{"", "{}", `{"at":5,"quality":"huge"}`} {
		if code, _ := send(t, http.MethodPost, srv.URL+base+"/play", owner.Token, body); code != 400 {
			t.Errorf("play %s = %d", body, code)
		}
	}
}

func TestFootageWithoutAUser(t *testing.T) {
	gw := detectionsGateway(t)
	owner, err := auth.NewTokenStorage(gw.sessions.DB(), "test-secret").CreateToken(auth.CreateTokenRequest{ClientName: "aegis-test"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gw.buildHTTPServer().Handler)
	defer srv.Close()
	for path, want := range map[string]int{footagePath: 503, "/api/cameras/" + testCam + "/footage/still?at=5": 503, "/api/cameras": 200, detectionsPath: 200} {
		if status, _, _ := cameraGet(t, srv.URL, path, owner.Token); status != want {
			t.Errorf("GET %s = %d, want %d", path, status, want)
		}
	}
}

func TestFootageFollowsTheRecordingsSwitch(t *testing.T) {
	gw := footageGateway(t)
	root := enableTestMembers(t, gw, "m_kid")
	kid := memberToken(t, gw, "kid-phone", "m_kid")
	srv := httptest.NewServer(gw.buildHTTPServer().Handler)
	defer srv.Close()
	at := time.Now().Add(-time.Hour).UnixMilli()
	play := "/api/cameras/" + testCam + "/footage/play"
	want := func(when string, code int) {
		t.Helper()
		if status, _, _ := cameraGet(t, srv.URL, footagePath, kid); status != code {
			t.Errorf("%s: list = %d, want %d", when, status, code)
		}
		if status, body := send(t, http.MethodPost, srv.URL+play, kid, fmt.Sprintf(`{"at":%d}`, at)); status != code {
			t.Errorf("%s: play = %d %s, want %d", when, status, body, code)
		}
	}
	want("no switch", 403)
	if err := setMemberCameras(t, root, "m_kid", true); err != nil {
		t.Fatal(err)
	}
	want("cameras alone", 403)
	setMemberRecordings(t, root, "m_kid", true)
	want("both", 200)
	log, _ := os.ReadFile(filepath.Join(root, "logs", "principals.jsonl"))
	if !bytes.Contains(log, []byte(`"action":"play"`)) || bytes.Contains(log, []byte(fmt.Sprint(at))) {
		t.Errorf("audit: %s", log)
	}
}

func TestFootageIsOffered(t *testing.T) {
	gw := footageGateway(t)
	c := &Client{Owner: true}
	gw.surface = nil
	if gw.footageOffered(c) {
		t.Error("offered without cameras.v1")
	}
	_ = protocol.CapabilityCamerasFootageV1
}

func TestFootageInTheStatusCheck(t *testing.T) {
	gw := footageGateway(t)
	if _, err := gw.cameras.Cameras(t.Context()); err != nil {
		t.Fatal(err)
	}
	if c, _ := gw.camerasCheck(); !strings.Contains(c.Detail, "recorded video on, 0 playing") {
		t.Errorf("check says %q", c.Detail)
	}
	old := gw.cameras
	defer func() { gw.cameras = old }()
	_, nvr := cameraGateway(t)
	nvr.SetFootage(cameratest.Footage{Username: "viewer", Password: "another", Recording: &cameratest.Recording{}})
	svc, err := camera.New(camera.Options{URL: nvr.URL, APIKey: nvr.APIKey, InsecureTLS: true, Username: "viewer", Password: "synthetic-word"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	gw.cameras = svc
	_, _ = svc.Cameras(t.Context())
	_, _ = svc.Footage().Cameras(t.Context())
	if c, _ := gw.camerasCheck(); c.State != hoststat.Warn || !strings.Contains(c.Detail, "refuses the sign-in") {
		t.Errorf("check says %v %q", c.State, c.Detail)
	}
}

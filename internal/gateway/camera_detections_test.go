//go:build with_unifi

package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/auth"
	"conduit/internal/camera/detections"
	"conduit/internal/database"
	"conduit/internal/members"
	"conduit/internal/protocol"
	"conduit/internal/surface"
)

const testCam2 = "cam0000000000000000000002"

// detectionsGateway is a camera gateway that stores detections.
func detectionsGateway(t *testing.T) *Gateway {
	t.Helper()
	gw, _ := cameraGateway(t)
	startDetections(t, gw)
	return gw
}

func startDetections(t *testing.T, gw *Gateway) {
	t.Helper()
	// A file of its own: the test gateway's database is in memory, where a
	// second connection would find an empty one.
	db, err := sql.Open("sqlite", database.BuildDSN(filepath.Join(t.TempDir(), "g.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := database.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	rec, err := detections.Start(context.Background(), detections.Options{
		DB: db, Dir: t.TempDir(),
		Take: func(context.Context, string, time.Time) ([]byte, error) {
			return []byte{0xFF, 0xD8, 0xFF, 0xD9}, nil
		},
		Changed:   func(d detections.Detection) { gw.sendCameraEvent(&protocol.CameraEvent{Detection: &d}) },
		Listening: func(on bool) { gw.sendCameraEvent(&protocol.CameraEvent{Listening: &on}) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rec.Close)
	gw.detections = rec
}

func setMemberRecordings(t *testing.T, root, id string, on bool) {
	t.Helper()
	f, err := members.Load(members.Path(root))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetRecordings(id, on); err != nil {
		t.Fatal(err)
	}
	if err := members.Save(members.Path(root), f); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Duration(time.Now().UnixNano()%1000+5) * time.Second)
	_ = os.Chtimes(members.Path(root), future, future)
}

func TestDetectionRoutes(t *testing.T) {
	gw := detectionsGateway(t)
	owner, err := auth.NewTokenStorage(gw.sessions.DB(), "test-secret").CreateToken(auth.CreateTokenRequest{ClientName: "aegis-test"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gw.buildHTTPServer().Handler)
	defer srv.Close()
	now := time.Now().UnixMilli()
	gw.detections.Feed(true)
	gw.detections.Event(detections.Event{ID: "a", Camera: testCam, Kinds: []string{"person"}, Start: now - 2000})
	gw.detections.Event(detections.Event{ID: "b", Camera: testCam2, Kinds: []string{"vehicle"}, Start: now - 1000, End: now - 500})
	type answer struct {
		Detections []detections.Detection `json:"detections"`
		Next       string                 `json:"next"`
		Watched    []detections.Span      `json:"watched"`
		Listening  bool                   `json:"listening"`
		Days       int                    `json:"days"`
	}
	get := func(query string) (a answer) {
		t.Helper()
		status, _, body := cameraGet(t, srv.URL, detectionsPath+query, owner.Token)
		if status != http.StatusOK || json.Unmarshal(body, &a) != nil {
			t.Fatalf("GET %s = %d %s", query, status, body)
		}
		return a
	}
	deadline := time.Now().Add(10 * time.Second)
	a := get("")
	for ; (len(a.Detections) != 2 || !a.Detections[0].Still || !a.Detections[1].Still) && time.Now().Before(deadline); a = get("") {
		time.Sleep(10 * time.Millisecond)
	}
	if len(a.Detections) != 2 || a.Detections[0].Camera != testCam2 || !a.Listening || len(a.Watched) != 1 || a.Days != 30 {
		t.Fatalf("all: %+v", a)
	}
	if a = get("?camera=" + testCam + "&kind=person,animal"); len(a.Detections) != 1 || a.Detections[0].Kind != "person" {
		t.Errorf("filtered: %+v", a)
	}
	if a = get("?limit=1"); len(a.Detections) != 1 || a.Next == "" {
		t.Errorf("first page: %+v", a)
	} else if a = get("?limit=1&before=" + a.Next); len(a.Detections) != 1 || a.Detections[0].Camera != testCam {
		t.Errorf("second page: %+v", a)
	}
	// An empty period answers with lists, never null.
	_, _, body := cameraGet(t, srv.URL, detectionsPath+"?from=1000&to=2000", owner.Token)
	if !strings.Contains(string(body), `"detections":[]`) || !strings.Contains(string(body), `"watched":[]`) {
		t.Errorf("empty = %s", body)
	}
	status, h, _ := cameraGet(t, srv.URL, fmt.Sprintf("%s/%d/still", detectionsPath, get("").Detections[0].ID), owner.Token)
	if status != http.StatusOK || h.Get("Content-Type") != "image/jpeg" || h.Get("Cache-Control") != "no-store" {
		t.Errorf("still = %d %v", status, h)
	}
	for path, want := range map[string]int{
		"/999/still": http.StatusNotFound, "/x/still": http.StatusNotFound, "/1": http.StatusNotFound, "/1/film": http.StatusNotFound,
		"?from=yesterday": 400, "?from=9&to=9": 400, "?kind=ghost": 400, "?camera=a%20b": 400, "?limit=0": 400, "?limit=99999": 400, "?before=junk": 400,
	} {
		if status, _, _ := cameraGet(t, srv.URL, detectionsPath+path, owner.Token); status != want {
			t.Errorf("GET %s = %d, want %d", path, status, want)
		}
	}
	gw.detections.Close()
	gw.detections = nil
	if status, _, _ := cameraGet(t, srv.URL, detectionsPath, owner.Token); status != http.StatusServiceUnavailable {
		t.Errorf("not stored = %d, want 503", status)
	}
}

// Looking back takes a switch of its own, read on every request.
func TestDetectionsFollowTheRecordingsSwitch(t *testing.T) {
	gw := detectionsGateway(t)
	root := enableTestMembers(t, gw, "m_kid")
	kid := memberToken(t, gw, "kid-phone", "m_kid")
	bot, err := auth.NewTokenStorage(gw.sessions.DB(), "test-secret").CreateToken(auth.CreateTokenRequest{
		ClientName: "bot", Metadata: map[string]string{auth.MetadataKeyRole: auth.RoleAutomation}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gw.buildHTTPServer().Handler)
	defer srv.Close()
	want := func(when string, list, still, live int) {
		t.Helper()
		for path, code := range map[string]int{detectionsPath: list, detectionsPath + "/1/still": still, "/api/cameras": live} {
			if status, _, body := cameraGet(t, srv.URL, path, kid); status != code {
				t.Errorf("%s: GET %s = %d %s, want %d", when, path, status, body, code)
			}
		}
	}
	want("no switch", 403, 403, 403)
	setMemberRecordings(t, root, "m_kid", true)
	want("recordings without cameras", 403, 403, 403)
	if err := setMemberCameras(t, root, "m_kid", true); err != nil {
		t.Fatal(err)
	}
	want("both", 200, 404, 200)
	setMemberRecordings(t, root, "m_kid", false)
	want("cameras alone", 403, 403, 200)
	for _, token := range []string{bot.Token} {
		if status, _, _ := cameraGet(t, srv.URL, detectionsPath, token); status != http.StatusForbidden {
			t.Errorf("automation = %d, want 403", status)
		}
	}
	if status, _, _ := cameraGet(t, srv.URL, detectionsPath, ""); status != http.StatusUnauthorized {
		t.Errorf("no token = %d, want 401", status)
	}
	raw, _ := os.ReadFile(root + "/logs/principals.jsonl")
	if !strings.Contains(string(raw), `"detections"`) {
		t.Errorf("the audit log lacks the look back:\n%s", raw)
	}
}

// Detections reach the open apps that asked and may see them, and nobody
// else; the node reaches the others as text.
func TestDetectionsReachOpenClients(t *testing.T) {
	src, _ := cameraGateway(t)
	ph := newPagesHarness(t)
	ph.gw.cameras = src.cameras
	startDetections(t, ph.gw)
	root := enableTestMembers(t, ph.gw, "m_kid")
	caps := []string{protocol.CapabilitySurfaceV1, protocol.CapabilityCamerasV1, protocol.CapabilityCamerasEventsV1}
	older, app := ph.connect("older", true), ph.connect("app", true)
	ph.gw.handleClientHello(app, &protocol.ClientHello{Client: "test", Capabilities: caps})
	app.setHomeCapable(true)
	kid := newMemberWSClient("kid", "m_kid")
	ph.gw.ws.ClientMu.Lock()
	ph.gw.ws.Clients["kid"] = kid
	ph.gw.ws.ClientMu.Unlock()
	ph.gw.handleClientHello(kid, &protocol.ClientHello{Client: "test", Capabilities: caps})
	offered := func(c *Client) bool {
		return hasCapability(ph.gw.gatewayInfo(c).Supports, protocol.CapabilityCamerasEventsV1)
	}
	if err := setMemberCameras(t, root, "m_kid", true); err != nil {
		t.Fatal(err)
	}
	if !offered(app) || offered(kid) {
		t.Fatalf("offered to the owner %v, to a member without the switch %v", offered(app), offered(kid))
	}
	frames := func(c *Client) (n int) {
		for {
			select {
			case b := <-c.Send:
				if strings.Contains(string(b), `"camera_event"`) {
					n++
				}
			default:
				return n
			}
		}
	}
	for _, c := range []*Client{older, app, kid} {
		frames(c)
	}
	d := detections.Detection{ID: 1, Camera: testCam, Kind: "person", Kinds: []string{"person"}, Start: 1}
	ph.gw.sendCameraEvent(&protocol.CameraEvent{Detection: &d})
	if a, b, c := frames(app), frames(older), frames(kid); a != 1 || b != 0 || c != 0 {
		t.Errorf("sent to app %d, older %d, member %d", a, b, c)
	}
	setMemberRecordings(t, root, "m_kid", true)
	ph.gw.sendCameraEvent(&protocol.CameraEvent{Detection: &d})
	if !offered(kid) || frames(kid) != 1 {
		t.Error("a member with the switch is not told")
	}
	frames(app)

	if _, err := ph.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "camera-timeline", Title: "Detections",
		Root: surface.Node{"type": "camera_timeline"}}}); err != nil {
		t.Fatal(err)
	}
	if f := lastFrame(t, app); !strings.Contains(f, `"camera_timeline"`) {
		t.Errorf("app: %s", f)
	}
	if f := lastFrame(t, older); strings.Contains(f, `"camera_timeline"`) || !strings.Contains(f, "newer version") {
		t.Errorf("older: %s", f)
	}
}

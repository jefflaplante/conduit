//go:build with_unifi

package gateway

import (
	"context"
	"strings"
	"testing"

	"conduit/internal/camera"
	"conduit/internal/camera/cameratest"
	"conduit/internal/house"
	"conduit/internal/members"
	"conduit/internal/protocol"
	"conduit/internal/tools/types"
)

// useCameras gives gw the cameras of a fake console.
func useCameras(t *testing.T, gw *Gateway, cams ...cameratest.Camera) *cameratest.NVR {
	t.Helper()
	nvr, err := cameratest.Start(cameratest.Options{Cameras: cams})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nvr.Close)
	svc, err := camera.New(camera.Options{URL: nvr.URL, APIKey: nvr.APIKey, InsecureTLS: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	gw.cameras = svc
	return nvr
}

func cameraClient(t *testing.T, eh *entityHarness, id string) *Client {
	t.Helper()
	c := houseClient(t, eh, id)
	c.setHouseCameras(true)
	return c
}

func houseIDs(t *testing.T, gw *Gateway, c *Client) []string {
	t.Helper()
	gw.handleHouseGet(c, &protocol.HouseGet{RequestID: "g"})
	return placedIDs(nextOfType(t, c, "house_state"))
}

func placedIDs(f map[string]interface{}) []string {
	var out []string
	for _, p := range f["placements"].([]interface{}) {
		out = append(out, p.(map[string]interface{})["entity"].(string))
	}
	return out
}

func TestHouseCameraPlacement(t *testing.T) {
	eh := newEntityHarness(t, true)
	addHouse(t, eh.gw, true)
	nvr := useCameras(t, eh.gw)
	mac, phone, old := cameraClient(t, eh, "mac"), cameraClient(t, eh, "phone"), houseClient(t, eh, "old")
	for _, c := range []*Client{mac, phone, old} {
		houseIDs(t, eh.gw, c)
		drainFrames(t, c)
	}
	entity := house.CameraEntity(testCam)
	at := sampleRoom(t, eh.gw, "ground", "Den", entity)

	// Only what the console has, and only from an app that shows cameras.
	for _, id := range []string{house.CameraEntity("cam9999"), house.CameraEntity("../x"), house.CameraEntity(""), "camera.porch"} {
		odd := at
		odd.Entity = id
		if f := placeIn(t, eh.gw, mac, odd); f["code"] != "unknown_entity" {
			t.Fatalf("%q: %v", id, f)
		}
	}
	if f := placeIn(t, eh.gw, old, at); f["code"] != "unknown_entity" {
		t.Fatalf("an older app placed it: %v", f)
	}
	if _, err := eh.gw.PlaceInRoom(context.Background(), types.RoomPlacement{House: "home", Entity: entity, Room: "Den", Height: 1}, false); err == nil {
		t.Fatal("the agent placed a camera")
	}

	at.Label, at.Shows = "Den camera", house.ShowsLight
	f := placeIn(t, eh.gw, mac, at)
	if p := f["placed"].(map[string]interface{}); f["ok"] != true || p["entity"] != entity || p["label"] != "Den camera" || p["shows"] != nil {
		t.Fatalf("placed = %v", f)
	}
	if f := nextOfType(t, phone, "house_changed"); f["placed"].(map[string]interface{})["entity"] != entity {
		t.Fatalf("phone: %v", f)
	}
	// The older app learns that something changed, and not what.
	if f := nextOfType(t, old, "house_changed"); f["rev"] != float64(1) || f["placed"] != nil || f["removed"] != nil {
		t.Fatalf("old: %v", f)
	}
	if ids := houseIDs(t, eh.gw, old); len(ids) != 0 {
		t.Fatalf("old: %v", ids)
	}
	if ids := eh.gw.houseShown(mac); len(ids) != 0 {
		t.Fatalf("a camera is asked for as an entity: %v", ids)
	}
	if v := eh.gw.Houses(); len(v[0].Placed) != 0 {
		t.Fatalf("the agent is told of it: %v", v[0].Placed)
	}

	// Offline, gone from the console, or the relay off: it keeps its place,
	// and can still be moved, named and taken out.
	nvr.SetOnline(testCam, false)
	for _, away := range []func(){
		func() {},
		func() { useCameras(t, eh.gw, cameratest.Camera{ID: "camother", Name: "Other", Online: true}) },
		func() { eh.gw.cameras = nil },
	} {
		away()
		at.Label += "!"
		if ids := houseIDs(t, eh.gw, mac); len(ids) != 1 || ids[0] != entity {
			t.Fatalf("lost: %v", ids)
		}
		if f := placeIn(t, eh.gw, mac, at); f["ok"] != true {
			t.Fatalf("renamed: %v", f)
		}
	}
	eh.gw.handleHouseUnplace(context.Background(), mac, &protocol.HouseUnplace{RequestID: "u", Entity: entity})
	if f := nextOfType(t, mac, "house_result"); f["ok"] != true {
		t.Fatalf("unplace = %v", f)
	}
	// Out of the house, it is as unknown as any.
	if f := placeIn(t, eh.gw, mac, at); f["code"] != "unknown_entity" {
		t.Fatalf("placed without a relay: %v", f)
	}
}

func TestHouseCameraPicker(t *testing.T) {
	eh := newEntityHarness(t, true)
	addHouse(t, eh.gw, true)
	useCameras(t, eh.gw)
	mac, old := cameraClient(t, eh, "mac"), houseClient(t, eh, "old")
	list := func(c *Client, query string) []string {
		var out []string
		for after, more := "", true; more; {
			eh.gw.handleHouseEntities(c, &protocol.HouseEntities{RequestID: "e", Query: query, After: after, Limit: 2})
			f := nextOfType(t, c, "house_entities_list")
			for _, e := range f["entities"].([]interface{}) {
				after = e.(map[string]interface{})["id"].(string)
				if len(out) > 0 && after <= out[len(out)-1] {
					t.Fatalf("not in order: %s after %v", after, out)
				}
				out = append(out, after)
			}
			more = f["more"] == true
		}
		return out
	}
	count := func(ids []string) (n int) {
		for _, id := range ids {
			if strings.HasPrefix(id, "camera:") {
				n++
			}
		}
		return n
	}
	all := list(mac, "")
	if count(all) == 0 || count(all) == len(all) {
		t.Fatalf("picker = %v", all)
	}
	if found := list(mac, "unifi"); count(found) != count(all) || len(found) != count(all) {
		t.Fatalf("search = %v", found)
	}
	if got := list(old, ""); count(got) != 0 || len(got) != len(all)-count(all) {
		t.Fatalf("older app = %v", got)
	}
	placeIn(t, eh.gw, mac, sampleRoom(t, eh.gw, "ground", "Den", house.CameraEntity(testCam)))
	if got := list(mac, ""); count(got) != count(all)-1 {
		t.Fatalf("placed and still listed: %v", got)
	}
}

// A member is told of a camera exactly while their switch is on.
func TestHouseCamerasForMembers(t *testing.T) {
	eh, root := memberEntityHarness(t, &members.HomeGrants{Entities: []string{"light.kitchen_ceiling"}})
	addHouse(t, eh.gw, true)
	useCameras(t, eh.gw)
	owner := cameraClient(t, eh, "mac")
	placeIn(t, eh.gw, owner, sampleRoom(t, eh.gw, "ground", "Den", "light.kitchen_ceiling"))
	houseTile(t, eh.gw)
	if _, err := eh.gw.surface.ShareHome("house", true); err != nil {
		t.Fatal(err)
	}
	c := memberHomeClient(eh.gw, "ana", "m_ana", true)
	c.setHouseCapable(true)
	c.setHouseCameras(true)
	eh.gw.helloEntities(c, true)
	eh.gw.sendGatewayInfo(c)
	houseIDs(t, eh.gw, c)
	frames(c)

	// Not a word of it: no id, no name, no place.
	at := sampleRoom(t, eh.gw, "ground", "Workshop", house.CameraEntity(testCam))
	at.Label = "Bench camera"
	placeIn(t, eh.gw, owner, at)
	if got := strings.Join(frames(c), "\n"); !strings.Contains(got, `"house_state"`) || strings.Contains(got, testCam) || strings.Contains(got, "Bench") || strings.Contains(got, "Workshop") {
		t.Fatalf("without the switch: %s", got)
	}
	if err := setMemberCameras(t, root, "m_ana", true); err != nil {
		t.Fatal(err)
	}
	eh.gw.resendGatewayInfo(c)
	if got := strings.Join(frames(c), "\n"); !strings.Contains(got, testCam) || !strings.Contains(got, "Bench camera") {
		t.Fatalf("with the switch: %s", got)
	}
	if f := placeIn(t, eh.gw, c, at); f["code"] != "not_allowed" {
		t.Fatalf("a member placed it: %v", f)
	}
	if err := setMemberCameras(t, root, "m_ana", false); err != nil {
		t.Fatal(err)
	}
	eh.gw.resendGatewayInfo(c)
	if got := strings.Join(frames(c), "\n"); !strings.Contains(got, `"house_state"`) || strings.Contains(got, testCam) || strings.Contains(got, "Bench") {
		t.Fatalf("after the switch went off: %s", got)
	}
	// Nor with the relay off.
	if err := setMemberCameras(t, root, "m_ana", true); err != nil {
		t.Fatal(err)
	}
	eh.gw.cameras = nil
	if ids := houseIDs(t, eh.gw, c); len(ids) != 1 || ids[0] != "light.kitchen_ceiling" {
		t.Fatalf("with the relay off: %v", ids)
	}
}

// The camera chosen for a door: kept through what an older app sends, taken
// back with auto, and nobody is told of it who is not told of cameras.
func TestHouseDoorCamera(t *testing.T) {
	eh := newEntityHarness(t, true)
	addHouse(t, eh.gw, true)
	useCameras(t, eh.gw)
	mac, phone, old := cameraClient(t, eh, "mac"), cameraClient(t, eh, "phone"), houseClient(t, eh, "old")
	for _, c := range []*Client{mac, phone, old} {
		eh.gw.handleHouseGet(c, &protocol.HouseGet{RequestID: "g"})
		if f := nextOfType(t, c, "house_state"); f["door_cameras"] != (c != old) {
			t.Fatalf("door_cameras = %v", f["door_cameras"])
		}
		drainFrames(t, c)
	}
	const door = "switch.desk_lamp"
	entity := house.CameraEntity(testCam)
	at := sampleRoom(t, eh.gw, "ground", "Den", door)
	stored := func() string {
		eh.gw.house.mu.RLock()
		defer eh.gw.house.mu.RUnlock()
		return eh.gw.house.placed["home"][door].Camera
	}
	place := func(c *Client, camera string) map[string]interface{} {
		at.Camera = camera
		return placeIn(t, eh.gw, c, at)
	}
	said := func(f map[string]interface{}) interface{} { return f["placed"].(map[string]interface{})["camera"] }

	for camera, code := range map[string]string{
		"camera:cam9999": "unknown_entity", "camera:": "invalid_request", "porch": "invalid_request", "camera:" + strings.Repeat("a", 200): "invalid_request",
	} {
		if f := place(mac, camera); f["code"] != code {
			t.Fatalf("%q: %v", camera, f)
		}
	}
	if f := place(mac, entity); said(f) != entity {
		t.Fatalf("chosen: %v", f)
	}
	if f := nextOfType(t, phone, "house_changed"); said(f) != entity {
		t.Fatalf("phone: %v", f)
	}
	if f := nextOfType(t, old, "house_changed"); f["placed"].(map[string]interface{})["entity"] != door || said(f) != nil {
		t.Fatalf("an older app is told: %v", f)
	}
	eh.gw.handleHouseGet(old, &protocol.HouseGet{RequestID: "g"})
	if f := nextOfType(t, old, "house_state"); f["placements"].([]interface{})[0].(map[string]interface{})["camera"] != nil {
		t.Fatalf("an older app is told: %v", f)
	}
	if v := eh.gw.Houses(); v[0].Placed[0].Camera != "" {
		t.Fatalf("the agent is told: %+v", v[0].Placed)
	}

	// An app that does not say, one that may not, and the agent.
	if f := place(old, ""); said(f) != nil || stored() != entity {
		t.Fatalf("an older app's move: %v, %q", f, stored())
	}
	if f := place(old, house.CameraNone); f["ok"] != true || stored() != entity {
		t.Fatalf("an app without cameras chose: %v, %q", f, stored())
	}
	if _, err := eh.gw.PlaceInRoom(context.Background(), types.RoomPlacement{House: "home", Entity: door, Room: "Workshop", Height: 1}, false); err != nil || stored() != entity {
		t.Fatalf("the agent's move: %v, %q", err, stored())
	}
	if f := place(mac, ""); said(f) != entity {
		t.Fatalf("a move: %v", f)
	}
	// Chosen, it stays a choice while the camera system is away.
	cameras := eh.gw.cameras
	eh.gw.cameras = nil
	if f := place(mac, entity); said(f) != entity {
		t.Fatalf("without a relay: %v", f)
	}
	eh.gw.cameras = cameras

	if f := place(mac, house.CameraNone); said(f) != "none" || stored() != "none" {
		t.Fatalf("none: %v", f)
	}
	if f := place(mac, house.CameraAuto); said(f) != nil || stored() != "" {
		t.Fatalf("auto: %v", f)
	}
	// It survives a restart.
	place(mac, entity)
	all, _, err := eh.gw.house.store.All(context.Background())
	if err != nil || all["home"][door].Camera != entity {
		t.Fatalf("stored = %+v %v", all["home"][door], err)
	}
}

// A member learns which camera a door has only while they may see cameras.
func TestHouseDoorCameraForMembers(t *testing.T) {
	eh, root := memberEntityHarness(t, &members.HomeGrants{Entities: []string{"light.kitchen_ceiling"}})
	addHouse(t, eh.gw, true)
	useCameras(t, eh.gw)
	owner := cameraClient(t, eh, "mac")
	houseTile(t, eh.gw)
	if _, err := eh.gw.surface.ShareHome("house", true); err != nil {
		t.Fatal(err)
	}
	c := memberHomeClient(eh.gw, "ana", "m_ana", true)
	c.setHouseCapable(true)
	c.setHouseCameras(true)
	eh.gw.helloEntities(c, true)
	eh.gw.sendGatewayInfo(c)
	houseIDs(t, eh.gw, c)
	frames(c)
	at := sampleRoom(t, eh.gw, "ground", "Den", "light.kitchen_ceiling")
	at.Camera = house.CameraEntity(testCam)
	placeIn(t, eh.gw, owner, at)
	if got := strings.Join(frames(c), "\n"); !strings.Contains(got, "light.kitchen_ceiling") || strings.Contains(got, testCam) {
		t.Fatalf("without the switch: %s", got)
	}
	if err := setMemberCameras(t, root, "m_ana", true); err != nil {
		t.Fatal(err)
	}
	eh.gw.resendGatewayInfo(c)
	if got := strings.Join(frames(c), "\n"); !strings.Contains(got, `"camera":"camera:`+testCam) || !strings.Contains(got, `"door_cameras":true`) {
		t.Fatalf("with the switch: %s", got)
	}
}

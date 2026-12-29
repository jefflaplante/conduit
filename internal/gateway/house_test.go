package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"conduit/internal/auth"
	"conduit/internal/entities/ha"
	"conduit/internal/house"
	"conduit/internal/members"
	"conduit/internal/protocol"
	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

// The house of these tests is invented (internal/house/testdata).
const samplePlan = "../house/testdata/sample.json"

// addHouse turns the house view on, with the sample plan stored as "home"
// when plan is set. The watcher is stopped: tests call it.
func addHouse(t *testing.T, gw *Gateway, plan bool) {
	t.Helper()
	gw.initHouse(t.TempDir())
	if gw.house == nil {
		t.Fatal("no house service")
	}
	gw.stopHouse()
	if plan {
		if _, err := gw.house.files.Import("home", samplePlan); err != nil {
			t.Fatal(err)
		}
		gw.watchHouses()
	}
}

func houseTile(t *testing.T, gw *Gateway) {
	t.Helper()
	if _, err := gw.surface.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "house", Title: "House",
		Root: surface.Node{"type": "house"}}}); err != nil {
		t.Fatal(err)
	}
}

func houseClient(t *testing.T, eh *entityHarness, id string) *Client {
	t.Helper()
	c := eh.client(t, id, "")
	c.setHouseCapable(true)
	return c
}

// sampleRoom is the middle of a room of the sample plan.
func sampleRoom(t *testing.T, gw *Gateway, floor, name, entity string) house.Placement {
	t.Helper()
	p, err := gw.house.files.Plan("home")
	if err != nil {
		t.Fatal(err)
	}
	r, ok := p.Room(floor, name)
	if !ok {
		t.Fatalf("no room %s", name)
	}
	return r.PlaceInRoom(entity, 1)
}

func placeIn(t *testing.T, gw *Gateway, c *Client, at house.Placement) map[string]interface{} {
	t.Helper()
	gw.handleHousePlace(context.Background(), c, &protocol.HousePlace{RequestID: "p", Placement: at})
	return nextOfType(t, c, "house_result")
}

func TestHouseIsOfferedOnceAPlanIsStored(t *testing.T) {
	eh := newEntityHarness(t, true)
	addHouse(t, eh.gw, false)
	c := houseClient(t, eh, "mac")
	has := func() bool {
		return slices.Contains(eh.gw.gatewayInfo(c).Supports, protocol.CapabilityHouseV1)
	}
	if has() {
		t.Fatal("offered without a plan")
	}
	if _, err := eh.gw.house.files.Import("home", samplePlan); err != nil {
		t.Fatal(err)
	}
	if !has() {
		t.Fatal("not offered with a plan")
	}
	for name, change := range map[string]func(*Client){
		"automation": func(c *Client) { c.Owner = false },
		"member":     func(c *Client) { *c = *memberHomeClient(eh.gw, "m", "m_ana", true) },
	} {
		o := newTestWSClient(name)
		change(o)
		o.setHouseCapable(true)
		if eh.gw.houseOffered(o) {
			t.Fatalf("offered to %s", name)
		}
		eh.gw.handleHouseGet(o, &protocol.HouseGet{RequestID: "g"})
		if f := nextOfType(t, o, "house_result"); f["code"] != "not_allowed" {
			t.Fatalf("%s: %v", name, f)
		}
	}
}

func TestHousePlacementsReachTheOtherDevices(t *testing.T) {
	eh := newEntityHarness(t, true)
	addHouse(t, eh.gw, true)
	mac, phone, old := houseClient(t, eh, "mac"), houseClient(t, eh, "phone"), eh.client(t, "old", "")
	for _, c := range []*Client{mac, phone} {
		eh.gw.handleHouseGet(c, &protocol.HouseGet{RequestID: "g"})
		f := nextOfType(t, c, "house_state")
		if f["house"] != "home" || f["plan"] == "" || f["editable"] != true || f["rev"] != float64(0) || f["request_id"] != "g" {
			t.Fatalf("state = %v", f)
		}
	}
	drainFrames(t, old)
	at := sampleRoom(t, eh.gw, "ground", "den", "switch.desk_lamp")
	f := placeIn(t, eh.gw, mac, at)
	if f["ok"] != true || f["rev"] != float64(1) || f["placed"].(map[string]interface{})["room"] != "Den" {
		t.Fatalf("result = %v", f)
	}
	f = nextOfType(t, phone, "house_changed")
	if f["rev"] != float64(1) || f["placed"].(map[string]interface{})["entity"] != "switch.desk_lamp" {
		t.Fatalf("change = %v", f)
	}
	if got := framesOfType(drainFrames(t, mac), "house_changed"); len(got) != 0 {
		t.Fatalf("the sender was told: %v", got)
	}
	if got := framesOfType(drainFrames(t, old), "house_changed"); len(got) != 0 {
		t.Fatalf("an old client was told: %v", got)
	}

	// What it is drawn as goes to the others, and stays when an app that
	// does not know it moves the device.
	at.Shows = house.ShowsSwitch
	if f := placeIn(t, eh.gw, mac, at); f["placed"].(map[string]interface{})["shows"] != "switch" {
		t.Fatalf("shows = %v", f)
	}
	if f := nextOfType(t, phone, "house_changed"); f["placed"].(map[string]interface{})["shows"] != "switch" {
		t.Fatalf("change = %v", f)
	}
	at.Shows, at.Label = "", "Lamp"
	if f := placeIn(t, eh.gw, phone, at); f["placed"].(map[string]interface{})["shows"] != "switch" {
		t.Fatalf("an older app's move lost it: %v", f)
	}
	nextOfType(t, mac, "house_changed")

	// Refusals change nothing.
	odd := at
	odd.Shows = "toaster"
	if f := placeIn(t, eh.gw, mac, odd); f["ok"] != false || f["code"] != "invalid_request" {
		t.Fatalf("odd: %v", f)
	}
	outside := at
	outside.X = 1e9
	scene := at
	scene.Entity = "scene.evening"
	unknown := at
	unknown.Entity = "light.nowhere"
	for code, p := range map[string]house.Placement{"invalid_request": outside, "unknown_entity": unknown} {
		if f := placeIn(t, eh.gw, mac, p); f["ok"] != false || f["code"] != code {
			t.Fatalf("%s: %v", code, f)
		}
	}
	if f := placeIn(t, eh.gw, mac, scene); f["code"] != "unknown_entity" {
		t.Fatalf("a scene was placed: %v", f)
	}

	eh.gw.handleHouseUnplace(context.Background(), mac, &protocol.HouseUnplace{RequestID: "u", Entity: "switch.desk_lamp"})
	if f := nextOfType(t, mac, "house_result"); f["ok"] != true || f["rev"] != float64(4) {
		t.Fatalf("unplace = %v", f)
	}
	if f := nextOfType(t, phone, "house_changed"); f["removed"] != "switch.desk_lamp" {
		t.Fatalf("change = %v", f)
	}
	eh.gw.handleHouseUnplace(context.Background(), mac, &protocol.HouseUnplace{RequestID: "u", Entity: "switch.desk_lamp"})
	if f := nextOfType(t, mac, "house_result"); f["code"] != "not_placed" {
		t.Fatalf("second unplace = %v", f)
	}
}

// A porch lamp keeps its place whatever an app that does not know of places
// outside sends about it.
func TestHouseDevicesOutside(t *testing.T) {
	eh := newEntityHarness(t, true)
	addHouse(t, eh.gw, true)
	mac, old := houseClient(t, eh, "mac"), houseClient(t, eh, "old")
	eh.gw.handleHouseGet(mac, &protocol.HouseGet{RequestID: "g"})
	if f := nextOfType(t, mac, "house_state"); f["outside"] != true {
		t.Fatalf("state = %v", f)
	}
	eh.gw.handleHouseGet(old, &protocol.HouseGet{RequestID: "g"})
	drainFrames(t, old)
	if _, err := eh.gw.PlaceInRoom(context.Background(), types.RoomPlacement{House: "home", Entity: "light.kitchen_ceiling", Room: "Den", Outside: "east", Height: 2.4}, true); err == nil {
		t.Fatal("placed behind an inner wall")
	}
	if _, err := eh.gw.PlaceInRoom(context.Background(), types.RoomPlacement{House: "home", Entity: "light.kitchen_ceiling", Room: "Den", Outside: "west", Height: 2.4}, false); err != nil {
		t.Fatal(err)
	}
	f := nextOfType(t, old, "house_changed")
	placed := f["placed"].(map[string]interface{})
	if placed["room"] != "Den" || placed["dy"] != float64(1) || placed["oy"] != 0.6 || placed["y"] != 7.6 {
		t.Fatalf("placed = %v", placed)
	}
	drainFrames(t, mac)
	at := eh.gw.house.placed["home"]["light.kitchen_ceiling"]
	at.OX, at.OY, at.Label = nil, nil, "Porch"
	if f := placeIn(t, eh.gw, old, at); f["placed"].(map[string]interface{})["oy"] != 0.6 {
		t.Fatalf("an older app's name lost it: %v", f)
	}
	in := sampleRoom(t, eh.gw, "ground", "Den", "light.kitchen_ceiling")
	if f := placeIn(t, eh.gw, old, in); f["placed"].(map[string]interface{})["oy"] != nil {
		t.Fatalf("moved in, and still outside: %v", f)
	}
	if f := placeIn(t, eh.gw, old, at); f["placed"].(map[string]interface{})["oy"] == nil {
		t.Fatalf("an older app's undo lost it: %v", f)
	}
}

func TestHousePickerPagesWhatIsNotPlaced(t *testing.T) {
	eh := newEntityHarness(t, true)
	addHouse(t, eh.gw, true)
	c := houseClient(t, eh, "mac")
	placeIn(t, eh.gw, c, sampleRoom(t, eh.gw, "ground", "Den", "light.kitchen_ceiling"))
	var got []string
	after := ""
	for {
		eh.gw.handleHouseEntities(c, &protocol.HouseEntities{RequestID: "e", After: after, Limit: 2})
		f := nextOfType(t, c, "house_entities_list")
		ids := frameIDs(f)
		got = append(got, ids...)
		if f["more"] != true {
			break
		}
		after = ids[len(ids)-1]
	}
	if want := []string{"alarm_control_panel.house", "cover.garage_door", "lock.front_door", "sensor.water_flow", "switch.desk_lamp"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("picker = %v", got)
	}
	eh.gw.handleHouseEntities(c, &protocol.HouseEntities{RequestID: "e", Query: "GARAGE"})
	if ids := frameIDs(nextOfType(t, c, "house_entities_list")); !reflect.DeepEqual(ids, []string{"cover.garage_door"}) {
		t.Fatalf("search = %v", ids)
	}
}

// A visible house node shows its placed devices: their state is pushed and
// they take commands, through the same checks. Nothing else does.
func TestHouseNodeShowsPlacedDevices(t *testing.T) {
	eh := newEntityHarness(t, true)
	addHouse(t, eh.gw, true)
	c := houseClient(t, eh, "mac")
	placeIn(t, eh.gw, c, sampleRoom(t, eh.gw, "ground", "Den", "light.kitchen_ceiling"))
	placeIn(t, eh.gw, c, sampleRoom(t, eh.gw, "ground", "Workshop", "lock.front_door"))
	command := func(id string) map[string]interface{} {
		return eh.command(t, c, entityCmd("r", id, "turn_on", "", "", ""))
	}
	if r := command("light.kitchen_ceiling"); r["code"] != "not_shown" {
		t.Fatalf("placed without a tile: %v", r)
	}
	houseTile(t, eh.gw)
	eh.gw.noteEntityHomeChanged()
	for {
		ids := frameIDs(eh.entityFrame(t, c))
		if slices.Contains(ids, "lock.front_door") && slices.Contains(ids, "light.kitchen_ceiling") {
			if slices.Contains(ids, "cover.garage_door") {
				t.Fatalf("a device that is not placed is shown: %v", ids)
			}
			break
		}
	}
	wantEntityResult(t, command("light.kitchen_ceiling"), "r", "light.kitchen_ceiling", "ok")
	if r := command("cover.garage_door"); r["code"] != "not_shown" {
		t.Fatalf("not placed: %v", r)
	}
	// The lock still asks.
	r := eh.command(t, c, entityCmd("u", "lock.front_door", "unlock", "", "", ""))
	if r["ok"] == true || r["needs"] != "confirm" {
		t.Fatalf("unlock = %v", r)
	}
	// A client that cannot draw the house is shown none of it.
	old := eh.client(t, "old", "")
	if r := eh.command(t, old, entityCmd("r", "light.kitchen_ceiling", "turn_on", "", "", "")); r["code"] != "not_shown" {
		t.Fatalf("old client: %v", r)
	}
}

func TestHouseNodeForOlderClients(t *testing.T) {
	ph := newPagesHarness(t)
	older, able := ph.connect("older", true), ph.connect("able", true)
	able.setHouseCapable(true)
	houseTile(t, ph.gw)
	if f := lastFrame(t, able); !strings.Contains(f, `"type":"house"`) {
		t.Errorf("able: %s", f)
	}
	if f := lastFrame(t, older); strings.Contains(f, `"type":"house"`) || !strings.Contains(f, "newer version") {
		t.Errorf("older: %s", f)
	}
}

func TestHousePlanRoute(t *testing.T) {
	gw, _ := createTestGatewayWithDiagnosticsConfig(t, true, nil)
	gw.search = &SearchService{}
	addHouse(t, gw, true)
	store := auth.NewTokenStorage(gw.sessions.DB(), "test-secret")
	owner, err := store.CreateToken(auth.CreateTokenRequest{ClientName: "aegis-test"})
	if err != nil {
		t.Fatal(err)
	}
	automation, err := store.CreateToken(auth.CreateTokenRequest{ClientName: "auto-test", Metadata: map[string]string{"role": auth.RoleAutomation}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gw.buildHTTPServer().Handler)
	defer srv.Close()
	get := func(path, token, etag string) (int, http.Header, string) {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.Uncompressed {
			resp.Header.Set("Was", "gzip")
		}
		return resp.StatusCode, resp.Header, string(body)
	}
	const path = "/api/houses/home/plan"
	status, h, body := get(path, owner.Token, "")
	if status != 200 || !strings.Contains(body, "Sunroom") || h.Get("ETag") == "" || h.Get("Was") != "gzip" {
		t.Fatalf("plan = %d %v", status, h)
	}
	if status, _, body := get(path, owner.Token, h.Get("ETag")); status != http.StatusNotModified || body != "" {
		t.Fatalf("again = %d %q", status, body)
	}
	for _, c := range []struct {
		path, token string
		want        int
	}{
		{path, "", 401}, {path, automation.Token, 403},
		{"/api/houses/other/plan", owner.Token, 404}, {"/api/houses/home", owner.Token, 404},
		{"/api/houses/..%2Fhome/plan", owner.Token, 404},
	} {
		if status, _, body := get(c.path, c.token, ""); status != c.want || strings.Contains(body, "Sunroom") {
			t.Errorf("%s = %d, want %d", c.path, status, c.want)
		}
	}
}

// The panel's automations are shown with the house, take commands with a
// confirmation, and reach clients as names and entity ids only.
func TestHouseAutomations(t *testing.T) {
	hh := newHAHarness(t, false)
	addHouse(t, hh.gw, true)
	src := hh.w.src
	src.SetStates([]ha.StateEvent{
		{EntityID: "light.living_room", State: "off", Attributes: haAttrs(t, `{"friendly_name":"Living room"}`)},
		{EntityID: "automation.dusk", State: "on", Attributes: haAttrs(t, `{"friendly_name":"Dusk lights","id":"17"}`)},
	})
	hh.waitTaken(t, "automation.dusk")
	src.SetRelations(map[string]ha.AutomationRefs{"automation.dusk": {
		Triggers: []ha.Ref{{Entity: "sensor.porch_light"}}, Targets: []ha.Ref{{Entity: "light.living_room"}}}})
	c := houseClient(t, hh.entityHarness, "mac")
	hh.gw.handleHouseGet(c, &protocol.HouseGet{RequestID: "g"})
	f := nextOfType(t, c, "house_state")
	list := f["automations"].([]interface{})
	if len(list) != 1 || f["relations"] != true {
		t.Fatalf("state = %v", f)
	}
	a := list[0].(map[string]interface{})
	if a["id"] != "automation.dusk" || !reflect.DeepEqual(a["targets"], []interface{}{"light.living_room"}) || len(a) != 4 {
		t.Fatalf("automation = %v", a)
	}
	run := entityCmd("r", "automation.dusk", "run", "", "", "")
	if r := hh.command(t, c, run); r["code"] != "not_shown" {
		t.Fatalf("without a tile: %v", r)
	}
	houseTile(t, hh.gw)
	if r := hh.command(t, c, run); r["needs"] != "confirm" {
		t.Fatalf("run = %v", r)
	}
	// The agent cannot put one somewhere.
	if _, err := hh.gw.PlaceInRoom(context.Background(), types.RoomPlacement{House: "home", Entity: "automation.dusk", Room: "Den"}, true); err == nil {
		t.Fatal("an automation has no place")
	}
}

// A member sees a house only while the owner shares its tile, with only
// their granted devices, and changes nothing.
func TestHouseForMembers(t *testing.T) {
	eh, _ := memberEntityHarness(t, &members.HomeGrants{Entities: []string{"light.kitchen_ceiling"}})
	addHouse(t, eh.gw, true)
	owner := houseClient(t, eh, "mac")
	placeIn(t, eh.gw, owner, sampleRoom(t, eh.gw, "ground", "Den", "light.kitchen_ceiling"))
	placeIn(t, eh.gw, owner, sampleRoom(t, eh.gw, "ground", "Workshop", "lock.front_door"))
	houseTile(t, eh.gw)
	c := memberHomeClient(eh.gw, "ana", "m_ana", true)
	c.setHouseCapable(true)
	eh.gw.helloEntities(c, true)
	if eh.gw.houseOffered(c) || len(eh.gw.houseShown(c)) != 0 {
		t.Fatal("offered before the tile is shared")
	}
	if _, err := eh.gw.surface.ShareHome("house", true); err != nil {
		t.Fatal(err)
	}
	if !eh.gw.houseOffered(c) {
		t.Fatal("not offered with the tile shared")
	}
	eh.gw.handleHouseGet(c, &protocol.HouseGet{RequestID: "g"})
	f := nextOfType(t, c, "house_state")
	placed := f["placements"].([]interface{})
	if f["editable"] != false || len(placed) != 1 || placed[0].(map[string]interface{})["entity"] != "light.kitchen_ceiling" ||
		len(f["automations"].([]interface{})) != 0 {
		t.Fatalf("member state = %v", f)
	}
	if f := placeIn(t, eh.gw, c, sampleRoom(t, eh.gw, "ground", "Den", "light.kitchen_ceiling")); f["code"] != "not_allowed" {
		t.Fatalf("member placed: %v", f)
	}
	eh.gw.handleHouseEntities(c, &protocol.HouseEntities{RequestID: "e"})
	if f := nextOfType(t, c, "house_result"); f["code"] != "not_allowed" {
		t.Fatalf("member picker: %v", f)
	}
	wantEntityResult(t, eh.command(t, c, entityCmd("r1", "light.kitchen_ceiling", "turn_on", "", "", "")), "r1", "light.kitchen_ceiling", "ok")
	if r := eh.command(t, c, entityCmd("r2", "lock.front_door", "unlock", "", "", "")); r["code"] != "not_shown" {
		t.Fatalf("member unlock: %v", r)
	}
}

// The watcher tells connections about a plan imported while they are open.
func TestHouseWatcher(t *testing.T) {
	eh := newEntityHarness(t, true)
	addHouse(t, eh.gw, true)
	c := houseClient(t, eh, "mac")
	eh.gw.handleHouseGet(c, &protocol.HouseGet{RequestID: "g"})
	drainFrames(t, c)
	eh.gw.watchHouses()
	if got := framesOfType(drainFrames(t, c), "house_state"); len(got) != 0 {
		t.Fatal("told of nothing")
	}
	if err := eh.gw.house.files.Remove("home"); err != nil {
		t.Fatal(err)
	}
	eh.gw.watchHouses()
	if f := nextOfType(t, c, "house_state"); f["plan"] != nil {
		t.Fatalf("state = %v", f)
	}
}

// A house on a plugin's tile opens no plan to a member, also when the
// owner shares that tile: only the owner's own shared house tile does.
func TestHouseOnAPluginTileOpensNothingToMembers(t *testing.T) {
	ph := newPagesHarness(t)
	scene := surface.Node{"type": "stack", "children": []interface{}{map[string]interface{}{"type": "house"}}}
	if _, err := ph.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, PluginDraw: "acme",
		Widget: &surface.Widget{ID: "plugin.acme.now", Title: "Now", Root: scene}}); err != nil {
		t.Fatal(err)
	}
	ph.hub.SetOwnerHouseholdTiles([]string{"plugin.acme.now"})
	if ts := ph.hub.SharedHomeTiles(); len(ts) != 1 {
		t.Fatalf("shared tiles = %v, want the plugin's", ts)
	}
	if got := ph.hub.SharedHouses(); len(got) != 0 {
		t.Fatalf("a plugin's tile opens %v", got)
	}
}

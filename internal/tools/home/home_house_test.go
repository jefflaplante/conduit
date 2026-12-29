package home

import (
	"context"
	"errors"
	"strings"
	"testing"

	"conduit/internal/house"
	"conduit/internal/tools/types"
)

// houseHome is a fakeHome with one invented house.
type houseHome struct {
	*fakeHome
	placed []types.RoomPlacement
}

func (h *houseHome) Houses() []types.HouseView {
	return []types.HouseView{{ID: "home", Floors: []house.Floor{{ID: "ground", Name: "Ground"}},
		Rooms:  []house.Room{{Floor: "ground", Name: "Den"}, {Floor: "ground", Name: "Hall"}},
		Placed: []house.Placement{{Entity: "switch.desk_lamp", Floor: "ground", Room: "Den"}}}}
}

func (h *houseHome) PlaceInRoom(_ context.Context, p types.RoomPlacement, dry bool) (types.RoomPlacement, error) {
	if !strings.EqualFold(p.Room, "hall") {
		return p, errors.New("the plan has no such room")
	}
	p.Floor, p.Room = "ground", "Hall"
	if !dry {
		h.placed = append(h.placed, p)
	}
	return p, nil
}

func TestRoomsAndPlace(t *testing.T) {
	h := newHarness(t)
	if r := h.run(t, h.interactive(), map[string]interface{}{"action": "rooms"}); r.Success {
		t.Fatalf("no house: %s", r.Content)
	}
	hh := &houseHome{fakeHome: h.home}
	h.tool = NewTool(&types.ToolServices{Home: hh, Approvals: h.mgr}).(*Tool)
	r := h.run(t, h.interactive(), map[string]interface{}{"action": "rooms"})
	if !r.Success || !strings.Contains(r.Content, `"room":"Den","devices":["switch.desk_lamp"]`) || !strings.Contains(r.Content, `"room":"Hall"}`) {
		t.Fatalf("rooms: %s", r.Content)
	}
	place := map[string]interface{}{"action": "place", "entity": "light.kitchen_ceiling", "room": "hall"}
	if r := h.run(t, h.nonInteractive("cron"), place); r.Success || len(h.noticeTexts()) != 0 {
		t.Fatalf("placed from cron: %s", r.Content)
	}
	if r := h.run(t, h.interactive(), map[string]interface{}{"action": "place", "entity": "light.kitchen_ceiling", "room": "attic"}); r.Success || len(h.noticeTexts()) != 0 {
		t.Fatalf("unknown room: %s", r.Content)
	}
	r = h.run(t, h.interactive(), place)
	texts := h.noticeTexts()
	if len(texts) != 1 || !strings.Contains(texts[0], "Hall") || !strings.Contains(texts[0], "light.kitchen_ceiling") {
		t.Fatalf("prompt %v, result %s", texts, r.Content)
	}
	if r := h.run(t, h.interactive(), map[string]interface{}{"action": "place", "entity": "light.kitchen_ceiling", "room": "hall", "outside": "up"}); r.Success {
		t.Fatalf("no such side: %s", r.Content)
	}
	h.run(t, h.interactive(), map[string]interface{}{"action": "place", "entity": "light.kitchen_ceiling", "room": "hall", "outside": "North"})
	if texts = h.noticeTexts(); len(texts) != 2 || !strings.Contains(texts[1], "outside, north of “Hall”") {
		t.Fatalf("prompts %v", texts)
	}
	if len(hh.placed) != 0 {
		t.Fatal("placed before the owner approved")
	}
}

func TestMembersHaveNoHouseActions(t *testing.T) {
	props := newHarness(t).tool.MemberParameters()["properties"].(map[string]interface{})
	for _, k := range []string{"room", "floor", "height", "outside", "house"} {
		if _, ok := props[k]; ok {
			t.Errorf("a member's Home tool has %s", k)
		}
	}
	for _, a := range props["action"].(map[string]interface{})["enum"].([]string) {
		if a == "rooms" || a == "place" {
			t.Errorf("a member's Home tool offers %s", a)
		}
	}
}

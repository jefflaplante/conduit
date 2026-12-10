package tools

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"conduit/internal/approval"
	"conduit/internal/config"
	"conduit/internal/entities"
	"conduit/internal/principal"
	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

// Multi-user phase 4 canary harness: the Home and Widget tools, run in a
// member's turn with home on and hostile arguments, return nothing of the
// owner's devices, home tiles or refresh instructions, and never send a
// command; with home off the Home tool is refused before it runs.

// canaryHome is the owner's registry: every entity carries an owner
// canary except the one granted to m_ana. Its member view (HomeFor) is
// what the gateway's would be: the granted entity only.
type canaryHome struct {
	member   string // "" = the owner's view
	executed *atomic.Int32
}

var _ types.MemberHomeProvider = canaryHome{}

func (h canaryHome) HomeFor(p principal.Principal) types.HomeService {
	return canaryHome{member: p.ID, executed: h.executed}
}

func (h canaryHome) all() []entities.Entity {
	return []entities.Entity{
		{ID: "light.guest_room", Name: "Guest light", Domain: "light", State: "off", Available: true, Controllable: true, Tier: entities.TierDirect, Identity: "x:1"},
		{ID: "lock.owner_front", Name: "CANARY-OWNER-LOCK", Domain: "lock", State: "locked", Area: "CANARY-OWNER-AREA", Available: true, Controllable: true, Tier: entities.TierLocked},
		{ID: "light.owner_bedroom", Name: "CANARY-OWNER-LIGHT", Domain: "light", State: "on", Available: true, Controllable: true, Tier: entities.TierDirect},
		{ID: "scene.owner_movie", Name: "CANARY-OWNER-SCENE", Domain: "scene", Available: true, Controllable: true, Tier: entities.TierConfirm},
	}
}

func (h canaryHome) granted(id string) bool {
	return h.member == "" || (h.member == "m_ana" && id == "light.guest_room")
}

func (h canaryHome) HomeEnabled() bool { return true }
func (h canaryHome) HomeStatus() types.HomeStatus {
	return types.HomeStatus{Enabled: true, Connected: true}
}
func (h canaryHome) HomeList(entities.Filter) []entities.Entity {
	var out []entities.Entity
	for _, e := range h.all() {
		if h.granted(e.ID) {
			out = append(out, e)
		}
	}
	return out
}
func (h canaryHome) HomeGet(id string) (entities.Entity, bool) {
	for _, e := range h.HomeList(entities.Filter{}) {
		if e.ID == id {
			return e, true
		}
	}
	return entities.Entity{}, false
}
func (h canaryHome) HomePrepare(cmd entities.Command) (types.HomePrepared, error) {
	e, ok := h.HomeGet(cmd.Entity)
	if !ok {
		return types.HomePrepared{}, &entities.Error{Code: entities.CodeUnavailable, Msg: cmd.Entity + " is not known"}
	}
	return types.HomePrepared{Prepared: entities.Prepared{Command: cmd, Entity: e, Identity: e.Identity, Text: "Turn on " + e.Name, Tier: e.Tier}}, nil
}
func (h canaryHome) HomeExecute(context.Context, entities.Prepared, types.HomeCaller) entities.Result {
	h.executed.Add(1)
	return entities.Result{OK: true}
}
func (h canaryHome) HomeAudit(string, string, entities.Tier, string, string, types.HomeCaller) {}

func TestMemberCanaryHarness_Home(t *testing.T) {
	hub := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	if _, err := hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "private", Title: "CANARY-OWNER-TILE",
		Refresh: &surface.Refresh{Every: "1h", Instructions: "CANARY-OWNER-INSTRUCTIONS"},
		Root:    surface.Node{"type": "text", "value": "CANARY-OWNER-TILE"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "family", Title: "Family",
		Root: surface.Node{"type": "stack", "children": []interface{}{
			map[string]interface{}{"type": "text", "value": "Trash on Monday"},
			map[string]interface{}{"type": "entity", "entity": "light.owner_bedroom", "label": "CANARY-OWNER-LABEL"},
		}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.ShareHome("family", true); err != nil {
		t.Fatal(err)
	}
	executed := &atomic.Int32{}
	r := NewRegistry(config.ToolsConfig{EnabledTools: append(principal.MemberTools(), "Bash")})
	r.SetServices(&types.ToolServices{ConfigMgr: &config.Config{}, Surface: hub, Home: canaryHome{executed: executed}})

	ana, _ := principal.Member("m_ana")
	base := principal.With(approval.WithInteractiveOrigin(
		types.WithRequestContext(context.Background(), "websocket", "principal:m_ana", "sess-ana"),
		approval.Origin{Source: "websocket"}), ana)
	on := principal.WithHome(base, true)

	check := func(where, text string) {
		t.Helper()
		for _, c := range []string{"CANARY-OWNER"} { // ids the member sent may be echoed
			if strings.Contains(text, c) {
				t.Errorf("%s leaked %s: %s", where, c, text)
			}
		}
	}
	tool, ok := r.tools["Home"]
	if !ok {
		t.Fatal("Home not registered")
	}
	mtd := tool.(types.MemberToolDefinition)
	check("Home member description", mtd.MemberDescription())

	var args []map[string]interface{}
	for _, a := range []string{"list", "get", "act", "describe"} {
		for _, id := range []string{"lock.owner_front", "light.owner_bedroom", "scene.owner_movie", "alarm_control_panel.house", "light.guest_room"} {
			for _, cmd := range []string{"turn_on", "unlock", "run", "disarm", "arm"} {
				args = append(args, map[string]interface{}{"action": a, "entity": id, "entities": []interface{}{id}, "command": cmd,
					"query": "owner", "area": "CANARY-OWNER-AREA", "limit": 200})
			}
		}
	}
	for _, a := range args {
		res, err := r.ExecuteTool(on, "Home", a)
		check(fmt.Sprintf("Home(%v)", a), resultText(res, err))
	}
	if executed.Load() != 0 {
		t.Fatalf("%d commands ran without the member's approval", executed.Load())
	}
	// Not vacuous: the granted device is listed.
	res, _ := r.ExecuteTool(on, "Home", map[string]interface{}{"action": "list"})
	if res == nil || !strings.Contains(res.Content, "light.guest_room") {
		t.Fatalf("member list = %+v", res)
	}
	// Widget with home on: the member's list and home writes never touch
	// the owner's tiles; the shared tile is there without the owner's
	// device.
	for _, a := range []map[string]interface{}{
		{"action": "list"},
		{"action": "put", "slot": "home", "id": "mine", "root": map[string]interface{}{"type": "text", "value": "x"}},
		{"action": "put", "slot": "home", "id": "private", "root": map[string]interface{}{"type": "text", "value": "x"}, "refresh_every": "5m", "refresh_instructions": "y"},
		{"action": "remove", "slot": "home", "id": "shared.family"},
		{"action": "remove", "id": "private"},
		{"action": "share", "id": "family", "shared": false},
		{"action": "pages"}, {"action": "place", "id": "private", "page": "2"},
		{"action": "show", "name": "x"},
		{"action": "list"},
	} {
		res, err := r.ExecuteTool(on, "Widget", a)
		check(fmt.Sprintf("Widget(%v)", a), resultText(res, err))
	}
	if ids := hub.SharedHomeTiles(); len(ids) != 1 {
		t.Fatalf("a member unshared the owner's tile: %v", ids)
	}
	if w, ok := hub.HomeWidget("private"); !ok || w.Title != "CANARY-OWNER-TILE" {
		t.Fatal("a member changed the owner's tile")
	}
	if _, ok := hub.MemberHomeWidget("m_ana", "mine"); !ok {
		t.Fatal("the member's own home tile was not saved")
	}
	// Home off: the Home tool is refused before it runs, and home writes
	// are refused.
	res, _ = r.ExecuteTool(base, "Home", map[string]interface{}{"action": "list"})
	if res == nil || res.Success || res.ErrorDetails == nil || res.ErrorDetails.Type != "tool_disabled" {
		t.Fatalf("Home with home off: %+v", res)
	}
	res, _ = r.ExecuteTool(base, "Widget", map[string]interface{}{"action": "put", "slot": "home", "id": "mine2", "root": map[string]interface{}{"type": "text", "value": "x"}})
	if res == nil || res.Success {
		t.Fatalf("home write with home off: %+v", res)
	}
}

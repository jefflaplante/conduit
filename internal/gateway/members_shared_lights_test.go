package gateway

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"conduit/internal/entities/ha"
	"conduit/internal/members"
	"conduit/internal/surface"
)

// A light on a tile the owner shares stays a control: a member who is
// granted its area switches and dims it and sees the new state; one who is
// not is shown "Unavailable" and refused; the owner's own buttons on the
// same tile are gone (a plugin's tile) or do nothing (the agent's).
func TestSharedTiles_GrantedLightsWork(t *testing.T) {
	const light, tap = "light.living_room", "living_room_tap"
	tiles := map[string]func(*testing.T, *haHarness, surface.Node){
		"shared.plugin.acme.lights": func(t *testing.T, hh *haHarness, root surface.Node) {
			if _, err := hh.gw.surface.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, PluginDraw: "acme",
				Widget: &surface.Widget{ID: "plugin.acme.lights", Title: "Lights", Root: root}}); err != nil {
				t.Fatal(err)
			}
			hh.gw.surface.SetOwnerHouseholdTiles([]string{"plugin.acme.lights"})
		},
		"shared.lights": func(t *testing.T, hh *haHarness, root surface.Node) {
			kids := root["children"].([]interface{})
			kids[1] = map[string]interface{}{"type": "action", "action_id": tap, "label": "Movie time",
				"mqtt": map[string]interface{}{"topic": "acme/movie/set", "payload": "HIDDEN-PAYLOAD"}}
			if _, err := hh.gw.surface.ApplyHome(&surface.Op{Op: surface.OpWidgetPut,
				Widget: &surface.Widget{ID: "lights", Title: "Lights", Root: root}}); err != nil {
				t.Fatal(err)
			}
			if _, err := hh.gw.surface.ShareHome("lights", true); err != nil {
				t.Fatal(err)
			}
		},
	}
	for id, share := range tiles {
		t.Run(id, func(t *testing.T) {
			hh := newHAHarness(t, false)
			gw := hh.gw
			gw.surface.SetMemberHomeDeliverer(gw.deliverMemberHome)
			gw.surface.SetSharedNotifier(gw.noteSharedHomeChanged)
			gw.surface.SetMemberHomeGate(gw.memberHomeGate)
			if err := hh.w.src.SetRegistries(ha.Registries{
				Entries:    []ha.RegistryEntry{{EntityID: light, UniqueID: "u1", Platform: "demo", AreaID: "lounge"}},
				Areas:      []ha.Area{{ID: "lounge", Name: "Lounge"}},
				Generation: hh.w.src.RegistryGeneration(),
			}); err != nil {
				t.Fatal(err)
			}
			for end := time.Now().Add(3 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				if e, ok := hh.h.reg.Get(light); ok && e.AreaID == "lounge" {
					break
				}
				if time.Now().After(end) {
					t.Fatal("the light never got its area")
				}
			}

			// Home Assistant reports what each call did, as the real one does.
			hh.caller.set(func(service string, data map[string]any) error {
				ev := ha.StateEvent{EntityID: light, State: "off", Attributes: haAttrs(t, `{"supported_color_modes":["brightness"]}`)}
				if service == "turn_on" {
					ev.State, ev.Attributes["brightness"] = "on", 128
					if pct, ok := data["brightness_pct"].(int); ok {
						ev.Attributes["brightness"] = pct * 255 / 100
					}
				}
				return hh.w.src.HandleStates([]ha.StateEvent{ev})
			}, 0)

			share(t, hh, surface.Node{"type": "stack", "children": []interface{}{
				map[string]interface{}{"type": "entity", "id": "owner-node", "entity": light, "label": "Sofa lamp",
					"show": "slider", "icon": "sofa", "style": "tile", "control": "classic"},
				map[string]interface{}{"type": "action", "action_id": tap, "label": "Movie time",
					"plugin": map[string]interface{}{"tool": "movie", "args": map[string]interface{}{"id": "HIDDEN-PAYLOAD"}}},
			}})

			root := enableTestMembers(t, gw, "m_alice", "m_bob")
			setMemberHome(t, root, "m_alice", true, &members.HomeGrants{Areas: []string{"lounge"}})
			setMemberHome(t, root, "m_bob", true, &members.HomeGrants{Areas: []string{"attic"}})
			alice := memberHomeClient(gw, "alice", "m_alice", true)
			gw.helloEntities(alice, true)

			// The tile keeps every property of the control, not the button.
			view := func(member string, c *Client) string {
				t.Helper()
				ws, _ := gw.surface.MemberHomeView(member, gw.memberViewAllowed(c.TurnPrincipal()))
				raw, _ := json.Marshal(ws)
				if !strings.Contains(string(raw), `"`+id+`"`) {
					t.Fatalf("%s is not shown %s: %s", member, id, raw)
				}
				if strings.Contains(string(raw), "HIDDEN-PAYLOAD") {
					t.Errorf("%s was sent what the button does: %s", member, raw)
				}
				if strings.HasPrefix(id, "shared.plugin.") && strings.Contains(string(raw), "Movie time") {
					t.Errorf("%s was sent the plugin's button: %s", member, raw)
				}
				return string(raw)
			}
			got := view("m_alice", alice)
			for _, want := range []string{`"entity":"` + light + `"`, `"label":"Sofa lamp"`, `"show":"slider"`,
				`"icon":"sofa"`, `"style":"tile"`, `"control":"classic"`} {
				if !strings.Contains(got, want) {
					t.Errorf("the member's light lacks %s: %s", want, got)
				}
			}

			// state waits for the light as alice is told of it.
			state := func(want string, brightness float64) {
				t.Helper()
				var e map[string]interface{}
				for end := time.Now().Add(3 * time.Second); time.Now().Before(end); {
					e = frameEntities(hh.entityFrame(t, alice))[light]
					attrs, _ := e["attributes"].(map[string]interface{})
					b, _ := attrs["brightness"].(float64)
					if e["state"] == want && e["controllable"] == true && (want != "on" || b == brightness) {
						return
					}
				}
				t.Fatalf("alice sees %v, want %s at %v", e, want, brightness)
			}
			state("on", 50)
			wantEntityResult(t, hh.command(t, alice, entityCmd("r1", light, "turn_off", "", "", "")), "r1", light, "ok")
			state("off", 0)
			wantEntityResult(t, hh.command(t, alice, entityCmd("r2", light, "set", `{"brightness":20}`, "", "")), "r2", light, "ok")
			state("on", 20)
			calls := hh.caller.recorded()
			if len(calls) != 2 || calls[1].service != "turn_on" || calls[1].data["brightness_pct"] != 20 {
				t.Fatalf("home assistant was asked %+v", calls)
			}

			// Not granted: no light, no state, no command.
			bob := memberHomeClient(gw, "bob", "m_bob", true)
			gw.helloEntities(bob, true)
			got = view("m_bob", bob)
			if strings.Contains(got, light) || strings.Contains(got, "Sofa lamp") || !strings.Contains(got, surface.UnavailableText) {
				t.Errorf("bob is shown the light: %s", got)
			}
			if r := hh.command(t, bob, entityCmd("r3", light, "turn_off", "", "", "")); r["ok"] != false {
				t.Errorf("bob switched the light: %v", r)
			}
			if n := len(hh.caller.recorded()); n != 2 {
				t.Errorf("bob's command reached home assistant (%d calls)", n)
			}
		})
	}
}

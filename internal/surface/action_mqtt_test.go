package surface

import (
	"strings"
	"testing"
)

func actionWithMQTT(mqtt interface{}) Node {
	return Node{"type": "stack", "children": []interface{}{
		map[string]interface{}{"type": "text", "value": "Office"},
		map[string]interface{}{"type": "action", "action_id": "lamp", "label": "Lamp", "mqtt": mqtt},
	}}
}

func TestActionMQTTValidation(t *testing.T) {
	ok := []struct {
		name string
		mqtt map[string]interface{}
	}{
		{"plain", map[string]interface{}{"topic": "home/office/lamp/set", "payload": "TOGGLE"}},
		{"json payload", map[string]interface{}{"topic": "home/office/lamp/set", "payload": `{"state":"ON"}`}},
		{"one-byte payload", map[string]interface{}{"topic": "home/office/lamp/set", "payload": "1"}},
		{"space inside a level", map[string]interface{}{"topic": "home/office lamp/set", "payload": "1"}},
		{"max sizes", map[string]interface{}{"topic": strings.Repeat("a", MaxMQTTTopicBytes), "payload": strings.Repeat("x", MaxMQTTPayloadBytes)}},
		{"dollar inside", map[string]interface{}{"topic": "home/$lamp", "payload": "1"}},
	}
	for _, c := range ok {
		if _, err := Validate(actionWithMQTT(c.mqtt), DefaultLimits()); err != nil {
			t.Errorf("%s: rejected: %v", c.name, err)
		}
	}

	const at = "root.children[1].mqtt"
	bad := []struct {
		name string
		mqtt interface{}
		path string
		want string
	}{
		{"not an object", "home/lamp", at, "must be an object"},
		{"extra key", map[string]interface{}{"topic": "a/b", "payload": "1", "retain": true}, at + ".retain", "unknown field"},
		{"qos key", map[string]interface{}{"topic": "a/b", "payload": "1", "qos": 1}, at + ".qos", "unknown field"},
		{"no topic", map[string]interface{}{"payload": "1"}, at + ".topic", "is required"},
		{"topic not string", map[string]interface{}{"topic": 3.0, "payload": "1"}, at + ".topic", "must be a string"},
		{"empty topic", map[string]interface{}{"topic": "", "payload": "1"}, at + ".topic", "must not be empty"},
		{"long topic", map[string]interface{}{"topic": strings.Repeat("a", MaxMQTTTopicBytes+1), "payload": "1"}, at + ".topic", "limit is 256"},
		{"bad utf8 topic", map[string]interface{}{"topic": "a/\xff", "payload": "1"}, at + ".topic", "UTF-8"},
		{"plus", map[string]interface{}{"topic": "zigbee2mqtt/+/set", "payload": "1"}, at + ".topic", "wildcards"},
		{"hash", map[string]interface{}{"topic": "home/#", "payload": "1"}, at + ".topic", "wildcards"},
		{"plus inside a level", map[string]interface{}{"topic": "home/a+b", "payload": "1"}, at + ".topic", "wildcards"},
		{"leading dollar", map[string]interface{}{"topic": "$SYS/broker", "payload": "1"}, at + ".topic", "reserved"},
		{"nul", map[string]interface{}{"topic": "a/\x00b", "payload": "1"}, at + ".topic", "control characters"},
		{"newline", map[string]interface{}{"topic": "a/b\nc", "payload": "1"}, at + ".topic", "control characters"},
		{"tab inside", map[string]interface{}{"topic": "a/b\tc", "payload": "1"}, at + ".topic", "control characters"},
		{"c1 control", map[string]interface{}{"topic": "a/\u0085b", "payload": "1"}, at + ".topic", "control characters"},
		{"delete", map[string]interface{}{"topic": "a/\x7fb", "payload": "1"}, at + ".topic", "control characters"},
		{"leading space", map[string]interface{}{"topic": " home/lamp", "payload": "1"}, at + ".topic", "white space"},
		{"trailing space", map[string]interface{}{"topic": "home/lamp ", "payload": "1"}, at + ".topic", "white space"},
		{"empty payload", map[string]interface{}{"topic": "a/b", "payload": ""}, at + ".payload", "must not be empty"},
		{"no payload", map[string]interface{}{"topic": "a/b"}, at + ".payload", "is required"},
		{"payload not string", map[string]interface{}{"topic": "a/b", "payload": map[string]interface{}{"state": "ON"}}, at + ".payload", "must be a string"},
		{"bad utf8 payload", map[string]interface{}{"topic": "a/b", "payload": "\xff"}, at + ".payload", "UTF-8"},
		{"long payload", map[string]interface{}{"topic": "a/b", "payload": strings.Repeat("x", MaxMQTTPayloadBytes+1)}, at + ".payload", "limit is 4096"},
	}
	for _, c := range bad {
		_, err := Validate(actionWithMQTT(c.mqtt), DefaultLimits())
		ve, ok := err.(*ValidationError)
		if !ok {
			t.Errorf("%s: err = %v, want a ValidationError", c.name, err)
			continue
		}
		if ve.Path != c.path || !strings.Contains(ve.Msg, c.want) {
			t.Errorf("%s: got %q, want path %q and %q", c.name, ve.Error(), c.path, c.want)
		}
	}

	// mqtt belongs to action nodes only.
	if _, err := Validate(Node{"type": "text", "value": "x", "mqtt": map[string]interface{}{"topic": "a/b", "payload": "1"}}, DefaultLimits()); err == nil {
		t.Error("mqtt on a text node was accepted")
	}
}

func TestStoreReturnsActionMQTT(t *testing.T) {
	s := NewStore(DefaultLimits(), 0)
	lamp := map[string]interface{}{"topic": "home/office/lamp/set", "payload": "TOGGLE"}
	root := Node{"type": "stack", "children": []interface{}{
		map[string]interface{}{"type": "action", "action_id": "lamp", "label": "Lamp", "mqtt": lamp},
		map[string]interface{}{"type": "action", "action_id": "ask", "label": "Ask"},
	}}
	if _, err := s.Apply("s1", &Op{Op: OpCanvasSet, Canvas: &Canvas{Root: root}}); err != nil {
		t.Fatal(err)
	}
	b, on := s.ActionMQTT("s1", "lamp")
	if !on || b == nil || b.Topic != "home/office/lamp/set" || b.Payload != "TOGGLE" {
		t.Fatalf("lamp = %+v, %v", b, on)
	}
	// The copy is the caller's.
	b.Topic = "changed"
	if again, _ := s.ActionMQTT("s1", "lamp"); again.Topic != "home/office/lamp/set" {
		t.Fatalf("the stored binding changed: %+v", again)
	}
	if b, on := s.ActionMQTT("s1", "ask"); !on || b != nil {
		t.Fatalf("ask = %+v, %v; want on screen without a binding", b, on)
	}
	if b, on := s.ActionMQTT("s1", "gone"); on || b != nil {
		t.Fatalf("gone = %+v, %v", b, on)
	}
	if _, on := s.ActionMQTT("other", "lamp"); on {
		t.Fatal("found in another session")
	}

	// A widget that shows the same id with another payload makes it
	// ambiguous: no binding, still on screen.
	if _, err := s.Apply("s1", &Op{Op: OpWidgetPut, Widget: &Widget{ID: "w", Root: Node{
		"type": "action", "action_id": "lamp", "label": "Lamp",
		"mqtt": map[string]interface{}{"topic": "home/office/lamp/set", "payload": "ON"},
	}}}); err != nil {
		t.Fatal(err)
	}
	if b, on := s.ActionMQTT("s1", "lamp"); !on || b != nil {
		t.Fatalf("mixed lamp = %+v, %v; want on screen without a binding", b, on)
	}
	// The same binding twice is not ambiguous.
	if _, err := s.Apply("s1", &Op{Op: OpWidgetPut, Widget: &Widget{ID: "w", Root: Node{
		"type": "action", "action_id": "lamp", "label": "Lamp", "mqtt": lamp,
	}}}); err != nil {
		t.Fatal(err)
	}
	if b, _ := s.ActionMQTT("s1", "lamp"); b == nil || b.Payload != "TOGGLE" {
		t.Fatalf("lamp after a matching widget = %+v", b)
	}
	// Taking the binding away is seen at once.
	if _, err := s.Apply("s1", &Op{Op: OpCanvasClear}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply("s1", &Op{Op: OpWidgetPut, Widget: &Widget{ID: "w", Root: Node{
		"type": "action", "action_id": "lamp", "label": "Lamp",
	}}}); err != nil {
		t.Fatal(err)
	}
	if b, on := s.ActionMQTT("s1", "lamp"); !on || b != nil {
		t.Fatalf("lamp without mqtt = %+v, %v", b, on)
	}
}

func TestHubReturnsHomeActionMQTT(t *testing.T) {
	hub := NewHub(NewStore(DefaultLimits(), 0))
	if _, err := hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: &Widget{ID: "lights", Title: "Lights", Root: Node{
		"type": "stack", "children": []interface{}{
			map[string]interface{}{"type": "action", "action_id": "desk_on", "label": "On",
				"mqtt": map[string]interface{}{"topic": "home/desk/set", "payload": `{"state":"ON"}`}},
			map[string]interface{}{"type": "action", "action_id": "desk_ask", "label": "Ask"},
		},
	}}}); err != nil {
		t.Fatal(err)
	}
	if b, on := hub.HomeActionMQTT("desk_on"); !on || b == nil || b.Topic != "home/desk/set" || b.Payload != `{"state":"ON"}` {
		t.Fatalf("desk_on = %+v, %v", b, on)
	}
	if b, on := hub.HomeActionMQTT("desk_ask"); !on || b != nil {
		t.Fatalf("desk_ask = %+v, %v", b, on)
	}
	if _, on := hub.HomeActionMQTT("nope"); on {
		t.Fatal("unknown action found")
	}
	// A home binding is not a session binding.
	if _, on := hub.Store().ActionMQTT("s1", "desk_on"); on {
		t.Fatal("home action found in a session")
	}
}

// Hidden and dismissed home tiles keep their actions for HasAction (the
// tap path decides about those as before) but never lend a binding.
func TestHiddenAndDismissedTilesHaveNoBinding(t *testing.T) {
	hub := NewHub(NewStore(DefaultLimits(), 0))
	hub.SetRefreshScheduler(&fakeRefresher{})
	tile := func(id string, hidden bool, refresh *Refresh) {
		t.Helper()
		if _, err := hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: &Widget{ID: id, Title: id, Hidden: hidden, Refresh: refresh,
			Root: Node{"type": "action", "action_id": id + "_btn", "label": "Go",
				"mqtt": map[string]interface{}{"topic": "home/" + id + "/set", "payload": "ON"}}}}); err != nil {
			t.Fatal(err)
		}
	}
	tile("shown", false, nil)
	tile("hidden", true, nil)
	tile("closed", false, &Refresh{Every: "1d", Instructions: "Keep it current"})
	if _, kept, err := hub.DismissHome("closed"); err != nil || !kept {
		t.Fatalf("dismiss: kept=%v err=%v", kept, err)
	}
	if b, on := hub.HomeActionMQTT("shown_btn"); !on || b == nil {
		t.Fatalf("shown tile: %+v, %v", b, on)
	}
	for _, id := range []string{"hidden_btn", "closed_btn"} {
		if b, on := hub.HomeActionMQTT(id); on || b != nil {
			t.Errorf("%s: %+v, %v; want no binding", id, b, on)
		}
		if !hub.HomeHasAction(id) {
			t.Errorf("%s: HomeHasAction changed", id)
		}
	}
	// A visible node with the same id as a hidden one is not made ambiguous
	// by it.
	if _, err := hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: &Widget{ID: "other", Title: "other",
		Root: Node{"type": "action", "action_id": "hidden_btn", "label": "Go",
			"mqtt": map[string]interface{}{"topic": "home/other/set", "payload": "OFF"}}}}); err != nil {
		t.Fatal(err)
	}
	if b, on := hub.HomeActionMQTT("hidden_btn"); !on || b == nil || b.Topic != "home/other/set" {
		t.Fatalf("visible twin of a hidden action: %+v, %v", b, on)
	}
}

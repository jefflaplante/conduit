package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"conduit/internal/entities"
)

func TestParseEntityCommand(t *testing.T) {
	raw := `{"type":"entity_command","request_id":"ec_1","entity":"light.kitchen_ceiling",
	  "action":"turn_on","value":{"brightness":40},"confirm_token":"ct_x","code":"1234"}`
	parsed, err := ParseMessage([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	m, ok := parsed.(*EntityCommand)
	if !ok {
		t.Fatalf("parsed %T", parsed)
	}
	if m.RequestID != "ec_1" || m.Entity != "light.kitchen_ceiling" || m.Action != "turn_on" || m.ConfirmToken.Reveal() != "ct_x" || m.Code.Reveal() != "1234" {
		t.Fatalf("%+v", m)
	}
	v, err := m.Validate()
	if err != nil || v["brightness"] != float64(40) {
		t.Fatalf("value %v err %v", v, err)
	}
}

// Neither the code nor the token can reach a log or an encoding through
// the frame, however it is printed, by value or by pointer.
func TestEntityCommandNeverPrintsSecrets(t *testing.T) {
	m := &EntityCommand{RequestID: "ec_2", Entity: "alarm_control_panel.house", Action: "disarm",
		Code: entities.NewSecret("987654"), ConfirmToken: entities.NewSecret("ct_secret")}
	var outs []string
	for _, v := range []any{*m, m} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
			outs = append(outs, fmt.Sprintf(verb, v))
		}
		var buf bytes.Buffer
		slog.New(slog.NewTextHandler(&buf, nil)).Info("frame", "msg", v, slog.Any("any", v))
		slog.New(slog.NewJSONHandler(&buf, nil)).Info("frame", "msg", v)
		outs = append(outs, buf.String())
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		outs = append(outs, string(b))
	}
	for _, s := range outs {
		if strings.Contains(s, "987654") || strings.Contains(s, "ct_secret") {
			t.Fatalf("secret printed: %s", s)
		}
	}
	var buf bytes.Buffer
	slog.New(slog.NewTextHandler(&buf, nil)).Info("frame", "msg", m)
	if !strings.Contains(buf.String(), "code=true") {
		t.Fatalf("log = %s", buf.String())
	}
}

func TestEntityCommandValidate(t *testing.T) {
	ok := EntityCommand{RequestID: "ec_" + strings.Repeat("a", 61), Entity: "cover.garage_door", Action: "set"}
	for _, tc := range []struct {
		name  string
		mut   func(*EntityCommand)
		valid bool
	}{
		{"ok", func(*EntityCommand) {}, true},
		{"uuid request id", func(m *EntityCommand) { m.RequestID = "ec_4A0B5C1D-0000-4000-8000-123456789ABC" }, true},
		{"null value", func(m *EntityCommand) { m.Value = json.RawMessage("null") }, true},
		{"empty value", func(m *EntityCommand) { m.Value = json.RawMessage("{}") }, true},
		{"value", func(m *EntityCommand) {
			m.Value = json.RawMessage(`{"position":40,"x":true,"hvac_mode":"heat"}`)
		}, true},
		{"empty request id", func(m *EntityCommand) { m.RequestID = "" }, false},
		{"long request id", func(m *EntityCommand) { m.RequestID += "a" }, false},
		{"request id charset", func(m *EntityCommand) { m.RequestID = "ec 1" }, false},
		{"request id newline", func(m *EntityCommand) { m.RequestID = "ec\n1" }, false},
		{"bad entity", func(m *EntityCommand) { m.Entity = "Cover.garage" }, false},
		{"unknown action", func(m *EntityCommand) { m.Action = "explode" }, false},
		{"array value", func(m *EntityCommand) { m.Value = json.RawMessage(`[1]`) }, false},
		{"string value", func(m *EntityCommand) { m.Value = json.RawMessage(`"on"`) }, false},
		{"nested", func(m *EntityCommand) { m.Value = json.RawMessage(`{"a":{"b":1}}`) }, false},
		{"list member", func(m *EntityCommand) { m.Value = json.RawMessage(`{"a":[1]}`) }, false},
		{"null member", func(m *EntityCommand) { m.Value = json.RawMessage(`{"a":null}`) }, false},
		{"too many members", func(m *EntityCommand) {
			m.Value = json.RawMessage(`{"a":1,"b":1,"c":1,"d":1,"e":1,"f":1,"g":1,"h":1,"i":1}`)
		}, false},
		{"too big", func(m *EntityCommand) {
			m.Value = json.RawMessage(`{"a":"` + strings.Repeat("x", MaxEntityValueBytes) + `"}`)
		}, false},
		{"long string", func(m *EntityCommand) { m.Value = json.RawMessage(`{"a":"` + strings.Repeat("x", 65) + `"}`) }, false},
		{"long token", func(m *EntityCommand) {
			m.ConfirmToken = entities.NewSecret(strings.Repeat("t", MaxEntityTokenBytes+1))
		}, false},
		{"long code", func(m *EntityCommand) { m.Code = entities.NewSecret(strings.Repeat("1", MaxEntityCodeBytes+1)) }, false},
	} {
		m := ok
		tc.mut(&m)
		_, err := m.Validate()
		if (err == nil) != tc.valid {
			t.Errorf("%s: err = %v, want valid=%v", tc.name, err, tc.valid)
		}
	}
	for _, a := range EntityActions {
		m := ok
		m.Action = a
		if _, err := m.Validate(); err != nil {
			t.Errorf("action %s refused: %v", a, err)
		}
	}
}

// The frames match the contract's field names; an empty snapshot is an
// empty list, never null.
func TestEntityFramesWireShape(t *testing.T) {
	b, _ := json.Marshal(&EntityState{BaseMessage: BaseMessage{Type: TypeEntityState}, Snapshot: true, Entities: []entities.Entity{}})
	if !strings.Contains(string(b), `"snapshot":true`) || !strings.Contains(string(b), `"entities":[]`) {
		t.Fatalf("snapshot = %s", b)
	}
	b, _ = json.Marshal(&EntityState{BaseMessage: BaseMessage{Type: TypeEntityState},
		Entities: []entities.Entity{entities.Placeholder("light.kitchen_ceiling")}})
	if strings.Contains(string(b), "snapshot") || !strings.Contains(string(b), `"state":"unknown"`) {
		t.Fatalf("delta = %s", b)
	}
	b, _ = json.Marshal(&EntityResult{BaseMessage: BaseMessage{Type: TypeEntityResult}, RequestID: "ec_2", Entity: "cover.garage_door",
		Needs: "confirm", Prompt: "Open?", ConfirmToken: "ct_1"})
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m["type"] != "entity_result" || m["request_id"] != "ec_2" || m["entity"] != "cover.garage_door" || m["ok"] != false ||
		m["needs"] != "confirm" || m["prompt"] != "Open?" || m["confirm_token"] != "ct_1" {
		t.Fatalf("result = %s", b)
	}
	if _, has := m["code"]; has {
		t.Fatalf("empty code sent: %s", b)
	}
}

// An entry without area or history is byte-identical to the v1.2 wire
// form (old clients see nothing new); with them, the keys are "area" and
// "history".
func TestEntityStateAreaAndHistoryOmittedWhenEmpty(t *testing.T) {
	e := entities.Entity{ID: "sensor.water_flow", Domain: "sensor", Name: "Water flow", State: "3.5", Available: true, History: []float64{}}
	b, err := json.Marshal(&EntityState{BaseMessage: BaseMessage{Type: TypeEntityState}, Snapshot: true, Entities: []entities.Entity{e}})
	if err != nil {
		t.Fatal(err)
	}
	want := `"entities":[{"id":"sensor.water_flow","domain":"sensor","name":"Water flow","state":"3.5","available":true,"controllable":false,"tier":"direct"}]`
	if !strings.Contains(string(b), want) {
		t.Fatalf("frame = %s", b)
	}
	e.Area, e.History = "Kitchen", []float64{3, 3.5}
	b, _ = json.Marshal(&EntityState{BaseMessage: BaseMessage{Type: TypeEntityState}, Snapshot: true, Entities: []entities.Entity{e}})
	if !strings.Contains(string(b), `"area":"Kitchen"`) || !strings.Contains(string(b), `"history":[3,3.5]`) {
		t.Fatalf("frame = %s", b)
	}
}

// no_answer (contract v1.6) is omitted when false, so a result without it
// is byte-identical to the frame older clients already decode; when set
// it is the key "no_answer".
func TestEntityResultNoAnswerWire(t *testing.T) {
	r := &EntityResult{BaseMessage: BaseMessage{Type: TypeEntityResult, ID: "er_1"}, RequestID: "ec_1",
		Entity: "lock.back_door", Code: "unavailable", Error: "Device offline."}
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"type":"entity_result","id":"er_1","timestamp":"0001-01-01T00:00:00Z","request_id":"ec_1",` +
		`"entity":"lock.back_door","ok":false,"code":"unavailable","error":"Device offline."}`
	if string(b) != want {
		t.Fatalf("frame =\n%s\nwant\n%s", b, want)
	}
	r.NoAnswer = true
	b, _ = json.Marshal(r)
	if string(b) != strings.TrimSuffix(want, "}")+`,"no_answer":true}` {
		t.Fatalf("frame = %s", b)
	}
}

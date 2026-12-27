package gateway

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// A mixer plugin as a shell script: the level of one invented room is a
// number in $ACME_DIR/level. `volume` sets it, and refuses 45 as too
// loud. The tile `today` shows a playhead, a round pause button, the
// room's slider (0 to 50 in steps of 5) and a row that opens the sheet
// `room`, which holds the same slider.
const mixerPlugin = `#!/bin/sh
D="$ACME_DIR"
[ -e "$D/level" ] || echo 20 > "$D/level"
slider() {
  printf '{"type":"slider","id":"vol","label":"Kitchen","value":%s,"min":0,"max":50,"step":5,' "$(cat "$D/level")"
  printf '"plugin":{"tool":"volume","args":{"room":"Kitchen","level":"{{input.value}}"}}}'
}
case "$2" in
manifest) cat <<'JSON'
{"protocol":1,"name":"acme","version":"0.1","description":"Acme mixer.","guide":"",
 "tools":[{"name":"volume","description":"Set a level.","input_schema":{"type":"object"},"effect":"write","changes":["today","room"]},
          {"name":"transport","description":"Pause.","input_schema":{"type":"object"},"effect":"write","changes":["today"]}],
 "views":[{"name":"today","title":"Now","description":"Now playing."},
          {"name":"room","title":"Room","description":"One room.","sheet":true}]}
JSON
;;
view)
  case "$3" in
  room) printf '{"ok":true,"root":{"type":"stack","children":['; slider; printf ']}}\n';;
  *)
    printf '{"ok":true,"root":{"type":"stack","children":['
    printf '{"type":"progress","id":"bar","value":0.5,"playhead":{"position_ms":60000,"duration_ms":120000,"playing":true,"as_of":"2026-01-06T03:10:00Z"}},'
    printf '{"type":"action","action_id":"pause","label":"Pause","icon":"pause","style":"round","on":true,"plugin":{"tool":"transport","args":{"action":"pause"}}},'
    slider
    printf ',{"type":"list","id":"rooms","items":[{"id":"kitchen","title":"Kitchen","sheet":{"view":"room","args":{"room":"Kitchen"}}}]}'
    printf ']}}\n';;
  esac
;;
call)
  req=$(cat); echo "$req" >> "$D/calls"
  case "$req" in
  *'"tool":"volume"'*)
    level=$(printf '%s' "$req" | sed -n 's/.*"level":\([0-9.]*\).*/\1/p')
    if [ "$level" = 45 ]; then echo '{"ok":false,"error":"too loud for this hour"}'; exit 0; fi
    echo "$level" > "$D/level";;
  esac
  echo '{"ok":true,"content":"Done.","changed":["today","room"]}'
;;
*) exit 2;;
esac
`

func newMixerHarness(t *testing.T, classes map[string]string) *pluginTileHarness {
	t.Helper()
	h := newPluginTileHarnessWith(t, mixerPlugin, []string{"today"}, classes)
	h.owner.Owner = true
	h.owner.setJournalCapable(true)
	h.owner.setSheetCapable(true)
	h.owner.setMediaNodesCapable(true)
	return h
}

func (h *pluginTileHarness) level() string {
	h.t.Helper()
	raw, err := os.ReadFile(filepath.Join(h.dir, "level"))
	if err != nil {
		h.t.Fatal(err)
	}
	return strings.TrimSpace(string(raw))
}

// slide sends one surface_slider and returns the answer: a surface_ack or
// an error_response.
func (h *pluginTileHarness) slide(c *Client, widget, node string, value *float64, req string) map[string]interface{} {
	h.t.Helper()
	drain(c)
	h.gw.handleSurfaceSlider(context.Background(), c, &protocol.SurfaceSlider{
		Scope: "home", WidgetID: widget, NodeID: node, Value: value, RequestID: req,
	})
	for i := 0; i < 16; i++ {
		out := waitFrame(h.t, c)
		if out["type"] == string(protocol.TypeSurfaceAck) || out["type"] == string(protocol.TypeErrorResponse) {
			return out
		}
	}
	h.t.Fatal("a surface_slider was not answered")
	return nil
}

func num(v float64) *float64 { return &v }

// storedSlider is the value of the slider on a stored tile or sheet.
func (h *pluginTileHarness) storedSlider(widget string) float64 {
	h.t.Helper()
	w, ok := h.hub.HomeWidget(widget)
	if !ok {
		h.t.Fatalf("no widget %s", widget)
	}
	s, ok := surface.FindSlider(w.Root, "vol")
	if !ok {
		h.t.Fatalf("no slider on %s", widget)
	}
	return s.Value
}

// Letting go of a slider calls the plugin's tool once, as a tap, with the
// value as a number: clamped to the range and snapped to the step. The
// tile is drawn again before the ack.
func TestPluginSlider(t *testing.T) {
	h := newMixerHarness(t, nil)
	if got := h.storedSlider(acmeToday); got != 20 {
		t.Fatalf("the tile starts at %v", got)
	}

	ack := h.slide(h.owner, acmeToday, "vol", num(33.4), "s1")
	if ok, _ := ack["ok"].(bool); !ok || ack["type"] != "surface_ack" || ack["action_id"] != "vol" ||
		ack["request_id"] != "s1" || ack["widget_id"] != acmeToday {
		t.Fatalf("ack = %v", ack)
	}
	if h.level() != "35" || h.storedSlider(acmeToday) != 35 {
		t.Fatalf("after 33.4 the level is %s and the tile shows %v", h.level(), h.storedSlider(acmeToday))
	}
	calls := strings.Split(strings.TrimSpace(h.calls()), "\n")
	if len(calls) != 1 || !strings.Contains(calls[0], `"args":{"level":35,"room":"Kitchen"}`) ||
		!strings.Contains(calls[0], `"context":{"origin":"tap","principal":"owner","attended":true,"root_origin":"tap"}`) {
		t.Fatalf("calls = %q", calls)
	}

	// Outside the range: the nearest end.
	h.slide(h.owner, acmeToday, "vol", num(900), "s2")
	if h.level() != "50" {
		t.Fatalf("after 900 the level is %s", h.level())
	}
	h.slide(h.owner, acmeToday, "vol", num(-4), "s3")
	if h.level() != "0" || h.storedSlider(acmeToday) != 0 {
		t.Fatalf("after -4 the level is %s", h.level())
	}

	// The plugin's refusal is the answer, with its reason; nothing moved.
	res := h.slide(h.owner, acmeToday, "vol", num(45), "s4")
	if res["type"] != "error_response" || res["code"] != "plugin_failed" || res["message"] != "too loud for this hour" ||
		res["request_id"] != "s4" || res["widget_id"] != acmeToday {
		t.Fatalf("refusal = %v", res)
	}
	if h.level() != "0" {
		t.Fatalf("a refused value was set: %s", h.level())
	}
}

// Every refusal has its code and reaches no plugin.
func TestPluginSliderRefusals(t *testing.T) {
	h := newMixerHarness(t, nil)
	if _, err := h.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "inbox", Title: "Inbox",
		Root: surface.Node{"type": "text", "value": "x"}}}); err != nil {
		t.Fatal(err)
	}
	notOwner := h.listClient("guest")
	notOwner.Owner = false
	homeless := h.listClient("homeless")
	homeless.Owner = true
	homeless.setHomeCapable(false)
	cases := []struct {
		name   string
		c      *Client
		widget string
		node   string
		value  *float64
		code   string
	}{
		{"not the owner", notOwner, acmeToday, "vol", num(10), protocol.ItemCodeForbidden},
		{"no home screen", homeless, acmeToday, "vol", num(10), protocol.ItemCodeForbidden},
		{"no value", h.owner, acmeToday, "vol", nil, surface.ItemCodeBadInput},
		{"malformed tile id", h.owner, "no such tile!", "vol", num(10), protocol.ItemCodeInvalid},
		{"not a plugin tile", h.owner, "inbox", "vol", num(10), surface.ItemCodeUnknownItem},
		{"no such tile", h.owner, "plugin.acme.gone", "vol", num(10), surface.ItemCodeUnknownItem},
		{"no such slider", h.owner, acmeToday, "treble", num(10), surface.ItemCodeUnknownItem},
		{"not a slider", h.owner, acmeToday, "bar", num(10), surface.ItemCodeUnknownItem},
	}
	for _, c := range cases {
		res := h.slide(c.c, c.widget, c.node, c.value, "r")
		if res["type"] != "error_response" || res["code"] != c.code || res["request_id"] != "r" {
			t.Errorf("%s: answer = %v, want code %s", c.name, res, c.code)
		}
	}
	// A frame with no number at all decodes to no value.
	var frame protocol.SurfaceSlider
	if err := json.Unmarshal([]byte(`{"type":"surface_slider","widget_id":"plugin.acme.today","node_id":"vol","value":null}`), &frame); err != nil || frame.Value != nil {
		t.Fatalf("decoded %+v, %v", frame, err)
	}
	msg, err := protocol.ParseMessage([]byte(`{"type":"surface_slider","widget_id":"plugin.acme.today","node_id":"vol","value":41,"request_id":"q"}`))
	if s, ok := msg.(*protocol.SurfaceSlider); err != nil || !ok || s.Value == nil || *s.Value != 41 || s.RequestID != "q" {
		t.Fatalf("ParseMessage = %#v, %v", msg, err)
	}
	if h.calls() != "" {
		t.Fatalf("a refused slider reached the plugin: %s", h.calls())
	}
}

// The tool policy judges a slider like a button.
func TestPluginSliderPolicy(t *testing.T) {
	h := newMixerHarness(t, map[string]string{"plugin.acme.volume": "deny"})
	res := h.slide(h.owner, acmeToday, "vol", num(10), "p1")
	if res["code"] != "plugin_refused" || res["request_id"] != "p1" || res["widget_id"] != acmeToday {
		t.Fatalf("refusal = %v", res)
	}
	if h.calls() != "" {
		t.Fatalf("a refused slider reached the plugin: %s", h.calls())
	}
}

// A slider on a sheet works for the connection that holds the sheet, and
// both the sheet and the tile follow.
func TestPluginSliderInSheet(t *testing.T) {
	h := newMixerHarness(t, nil)
	drain(h.owner)
	h.gw.handleSurfaceSheetOpen(context.Background(), h.owner, &protocol.SurfaceSheetOpen{
		Scope: "home", WidgetID: acmeToday, NodeID: "rooms", ItemID: "kitchen", RequestID: "open",
	})
	res := nextOfType(t, h.owner, string(protocol.TypeSurfaceSheet))
	sheet, _ := res["sheet_id"].(string)
	if ok, _ := res["ok"].(bool); !ok || !surface.IsPluginSheet(sheet) {
		t.Fatalf("open = %v", res)
	}
	raw, _ := json.Marshal(res["widget"])
	if !strings.Contains(string(raw), `"type":"slider"`) {
		t.Fatalf("a media client was sent the sheet as %s", raw)
	}

	ack := h.slide(h.owner, sheet, "vol", num(30), "sh1")
	if ok, _ := ack["ok"].(bool); !ok || ack["widget_id"] != sheet || ack["action_id"] != "vol" {
		t.Fatalf("ack = %v", ack)
	}
	if h.level() != "30" || h.storedSlider(sheet) != 30 || h.storedSlider(acmeToday) != 30 {
		t.Fatalf("level %s, sheet %v, tile %v", h.level(), h.storedSlider(sheet), h.storedSlider(acmeToday))
	}

	// A connection that does not hold the sheet cannot move its slider.
	other := h.listClient("other")
	other.Owner = true
	if res := h.slide(other, sheet, "vol", num(10), "sh2"); res["code"] != surface.ItemCodeUnknownItem {
		t.Fatalf("another connection's slide = %v", res)
	}
	if h.level() != "30" {
		t.Fatalf("level = %s", h.level())
	}

	// A connection that does not draw sliders is sent the sheet as buttons.
	older := h.listClient("older")
	older.Owner = true
	older.setJournalCapable(true)
	older.setSheetCapable(true)
	h.gw.handleSurfaceSheetOpen(context.Background(), older, &protocol.SurfaceSheetOpen{
		Scope: "home", WidgetID: acmeToday, NodeID: "rooms", ItemID: "kitchen", RequestID: "open2",
	})
	res = nextOfType(t, older, string(protocol.TypeSurfaceSheet))
	raw, _ = json.Marshal(res["widget"])
	if strings.Contains(string(raw), `"slider"`) || !strings.Contains(string(raw), `"action_id":"vol.minus"`) {
		t.Fatalf("an older client was sent the sheet as %s", raw)
	}
}

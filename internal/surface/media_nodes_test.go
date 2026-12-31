package surface

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// Every room and track here is invented.

const mediaScene = `{"type":"stack","children":[
  {"type":"text","value":"Paper Lanterns"},
  {"type":"progress","id":"bar","value":0.46,
   "playhead":{"position_ms":108000,"duration_ms":235000,"playing":true,"as_of":"2026-01-06T03:10:00Z"}},
  {"type":"stack","axis":"h","children":[
    {"type":"action","action_id":"previous","label":"Previous","icon":"previous","style":"round",
     "plugin":{"tool":"transport","args":{"action":"previous"}}},
    {"type":"action","action_id":"pause","label":"Pause","icon":"pause","style":"round","on":true,
     "plugin":{"tool":"transport","args":{"action":"pause"}}},
    {"type":"action","action_id":"like","label":"Like","icon":"heart",
     "plugin":{"tool":"like","args":{}}}]},
  {"type":"slider","id":"vol-kitchen","label":"Kitchen volume","value":34,"min":0,"max":100,"step":1,"tone":"accent","span":2,
   "plugin":{"tool":"volume","args":{"room":"Kitchen","level":"{{input.value}}","fade":false}}}
]}`

func TestMediaNodesValidate(t *testing.T) {
	st, err := Validate(decodeNode(t, mediaScene), DefaultLimits())
	if err != nil {
		t.Fatalf("the media scene was refused: %v", err)
	}
	if !reflect.DeepEqual(st.Actions, []string{"like", "pause", "previous"}) {
		t.Errorf("actions = %v", st.Actions)
	}
	// Defaults: 0 to 100 in steps of 1.
	if _, err := Validate(decodeNode(t, `{"type":"slider","id":"v","value":100,"plugin":{"tool":"volume","args":{"level":"{{input.value}}"}}}`), DefaultLimits()); err != nil {
		t.Fatalf("a slider with the defaults was refused: %v", err)
	}
	doc := SchemaDoc()
	for _, want := range []string{
		"- slider: ", "plugin*={tool*=string, args*=object}",
		"playhead={as_of*=string, duration_ms*=integer 0-8.64e+07, playing*=bool, position_ms*=integer 0-8.64e+07}",
		"icon=play|pause|stop|next|previous|heart|heart-fill|playlist-add|speaker|speaker-mute|shuffle|move|group|plus|minus",
		"style=square|round", "{{input.value}}",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("the schema doc does not mention %q", want)
		}
	}
	if strings.Contains(SchemaIndex(), "- slider: ") {
		t.Error("the index offers the slider, which only a plugin may place")
	}
}

func TestMediaNodesRejections(t *testing.T) {
	plugin := `"plugin":{"tool":"volume","args":{"level":"{{input.value}}"}}`
	ph := func(fields string) string { return `{"type":"progress","value":0.5,"playhead":{` + fields + `}}` }
	cases := map[string]string{
		"slider without an id":     `{"type":"slider","value":1,` + plugin + `}`,
		"slider id too long":       `{"type":"slider","id":"` + strings.Repeat("v", 59) + `","value":1,` + plugin + `}`,
		"slider without a value":   `{"type":"slider","id":"v",` + plugin + `}`,
		"slider without a plugin":  `{"type":"slider","id":"v","value":1}`,
		"max not above min":        `{"type":"slider","id":"v","value":5,"min":5,"max":5,` + plugin + `}`,
		"step of zero":             `{"type":"slider","id":"v","value":5,"step":0,` + plugin + `}`,
		"negative step":            `{"type":"slider","id":"v","value":5,"step":-1,` + plugin + `}`,
		"value under min":          `{"type":"slider","id":"v","value":-1,` + plugin + `}`,
		"value over max":           `{"type":"slider","id":"v","value":101,` + plugin + `}`,
		"value not a number":       `{"type":"slider","id":"v","value":"34",` + plugin + `}`,
		"slider with children":     `{"type":"slider","id":"v","value":1,` + plugin + `,"children":[]}`,
		"plugin without args":      `{"type":"slider","id":"v","value":1,"plugin":{"tool":"volume"}}`,
		"plugin without the value": `{"type":"slider","id":"v","value":1,"plugin":{"tool":"volume","args":{"room":"Kitchen"}}}`,
		"value inside other text":  `{"type":"slider","id":"v","value":1,"plugin":{"tool":"volume","args":{"level":"to {{input.value}}"}}}`,
		"another template":         `{"type":"slider","id":"v","value":1,"plugin":{"tool":"volume","args":{"level":"{{input.value}}","op":"{{op_id}}"}}}`,
		"typed text template":      `{"type":"slider","id":"v","value":1,"plugin":{"tool":"volume","args":{"level":"{{input.text}}"}}}`,
		"plugin tool not a name":   `{"type":"slider","id":"v","value":1,"plugin":{"tool":"Volume!","args":{"level":"{{input.value}}"}}}`,
		"plugin with a topic":      `{"type":"slider","id":"v","value":1,"plugin":{"tool":"volume","topic":"x","args":{"level":"{{input.value}}"}}}`,
		"nested argument":          `{"type":"slider","id":"v","value":1,"plugin":{"tool":"volume","args":{"level":"{{input.value}}","room":{"name":"Kitchen"}}}}`,
		"button on a slider's legacy id": `{"type":"stack","children":[
			{"type":"slider","id":"v","value":1,` + plugin + `},
			{"type":"action","action_id":"v.plus","label":"Up"}]}`,

		"playhead without a position": ph(`"duration_ms":1000,"playing":true,"as_of":"2026-01-06T03:10:00Z"`),
		"playhead without a duration": ph(`"position_ms":0,"playing":true,"as_of":"2026-01-06T03:10:00Z"`),
		"playhead without playing":    ph(`"position_ms":0,"duration_ms":1000,"as_of":"2026-01-06T03:10:00Z"`),
		"playhead without as_of":      ph(`"position_ms":0,"duration_ms":1000,"playing":false`),
		"negative position":           ph(`"position_ms":-1,"duration_ms":1000,"playing":true,"as_of":"2026-01-06T03:10:00Z"`),
		"fractional position":         ph(`"position_ms":1.5,"duration_ms":1000,"playing":true,"as_of":"2026-01-06T03:10:00Z"`),
		"duration over a day":         ph(`"position_ms":0,"duration_ms":86400001,"playing":true,"as_of":"2026-01-06T03:10:00Z"`),
		"playing not a boolean":       ph(`"position_ms":0,"duration_ms":1000,"playing":"yes","as_of":"2026-01-06T03:10:00Z"`),
		"as_of not a time":            ph(`"position_ms":0,"duration_ms":1000,"playing":true,"as_of":"just now"`),
		"as_of with an offset":        ph(`"position_ms":0,"duration_ms":1000,"playing":true,"as_of":"2026-01-05T19:10:00-08:00"`),
		"playhead with another field": ph(`"position_ms":0,"duration_ms":1000,"playing":true,"as_of":"2026-01-06T03:10:00Z","rate":2`),
		"playhead without a value":    `{"type":"progress","playhead":{"position_ms":0,"duration_ms":1000,"playing":true,"as_of":"2026-01-06T03:10:00Z"}}`,

		"unknown icon":  `{"type":"action","action_id":"a","label":"A","icon":"rocket"}`,
		"unknown style": `{"type":"action","action_id":"a","label":"A","style":"pill"}`,
		"a template in a button's args": `{"type":"action","action_id":"a","label":"A",
			"plugin":{"tool":"volume","args":{"level":"{{input.value}}"}}}`,
	}
	for name, scene := range cases {
		if _, err := Validate(decodeNode(t, scene), DefaultLimits()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A slider belongs to a plugin's own tile, like every other plugin call,
// and its tool is one the drawer checks.
func TestSliderOnlyInPluginTiles(t *testing.T) {
	hub := NewHub(NewStore(DefaultLimits(), 0))
	if _, err := hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: &Widget{ID: "music", Title: "Music", Root: decodeNode(t, mediaScene)}}); err == nil || !strings.Contains(err.Error(), "plugin") {
		t.Fatalf("a slider on an agent's tile: err = %v", err)
	}
	id := PluginTileID("acme", "now")
	if _, err := hub.ApplyHome(pluginTilePut(id, "acme", mediaScene, t)); err != nil {
		t.Fatalf("a slider on a plugin's tile: %v", err)
	}
	var tools []string
	for _, c := range ListPluginTools(decodeNode(t, mediaScene)) {
		tools = append(tools, c.Tool+"@"+c.Path)
	}
	want := []string{
		"transport@root.children[2].children[0].plugin", "transport@root.children[2].children[1].plugin",
		"like@root.children[2].children[2].plugin", "volume@root.children[3].plugin",
	}
	if !reflect.DeepEqual(tools, want) {
		t.Errorf("ListPluginTools = %v", tools)
	}
}

func TestSliderSnapAndArgs(t *testing.T) {
	root := decodeNode(t, mediaScene)
	s, ok := FindSlider(root, "vol-kitchen")
	if !ok || s.Label != "Kitchen volume" || s.Value != 34 || s.Min != 0 || s.Max != 100 || s.Step != 1 || s.Plugin.Tool != "volume" {
		t.Fatalf("FindSlider = %+v, %v", s, ok)
	}
	if _, ok := FindSlider(root, "bar"); ok {
		t.Error("a progress bar was found as a slider")
	}
	for in, want := range map[float64]float64{41: 41, 41.4: 41, 41.5: 42, -3: 0, 250: 100, 0: 0, 100: 100} {
		if got := s.Snap(in); got != want {
			t.Errorf("Snap(%v) = %v, want %v", in, got, want)
		}
	}
	// A step that does not divide the range: the top is the last step
	// inside it. Steps count from min, and binary noise is taken off.
	odd := Slider{Min: 1, Max: 10, Step: 4}
	for in, want := range map[float64]float64{10: 9, 8: 9, 6.9: 5, 2: 1} {
		if got := odd.Snap(in); got != want {
			t.Errorf("odd Snap(%v) = %v, want %v", in, got, want)
		}
	}
	fine := Slider{Min: 0, Max: 1, Step: 0.1}
	if got := fine.Snap(0.29); got != 0.3 {
		t.Errorf("fine Snap(0.29) = %v", got)
	}
	// The value reaches the tool as a number, the rest as written.
	args := s.Args(41)
	raw, _ := json.Marshal(args)
	if string(raw) != `{"fade":false,"level":41,"room":"Kitchen"}` {
		t.Errorf("Args = %s", raw)
	}
	if s.Plugin.Args["level"] != "{{input.value}}" {
		t.Error("Args changed the slider's own arguments")
	}
}

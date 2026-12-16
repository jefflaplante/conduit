package surface

import (
	"math"
	"strings"
	"time"
)

// The scene additions a media page needs (docs/rich-client.md, "Media
// controls"):
//
//   - `slider`: a leaf the user drags to a value (a room's volume). It
//     lives in a plugin's own tile or sheet and gives the value to one of
//     that plugin's tools, with no agent turn;
//   - on `progress`: `playhead`, where a track stands and whether it
//     plays, so the client moves the bar itself between redraws;
//   - on `action`: `icon` and `style: "round"`, an icon-only round button.
//
// A client says it draws them by declaring surface.media.v1. The others
// are sent a form made of nodes they already know (media_legacy.go). The
// stored scene is never changed.
//
//	{"type": "slider", "id": "vol-kitchen", "label": "Kitchen volume",
//	 "value": 34, "min": 0, "max": 100, "step": 1,
//	 "plugin": {"tool": "volume", "args": {"room": "Kitchen", "level": "{{input.value}}"}}}
//
// The client sends one surface_slider frame when the user lets go. The
// gateway clamps the value to the slider's range, snaps it to its step and
// gives it to the tool as a JSON number wherever an argument is the whole
// template {{input.value}}.

const (
	// SliderValueVar is the template a slider's plugin argument uses for
	// the value the user set.
	SliderValueVar = "input.value"
	// ActionStyleRound is the `style` of an action node drawn as a round,
	// icon-only button.
	ActionStyleRound = "round"
	// MaxPlayheadMS bounds a playhead's position and duration: a day.
	MaxPlayheadMS = 86_400_000
	// SliderMinusSuffix and SliderPlusSuffix end the action ids of the two
	// buttons a slider becomes for a client that does not draw sliders
	// (media_legacy.go).
	SliderMinusSuffix = ".minus"
	SliderPlusSuffix  = ".plus"
	// maxSliderID leaves room for those suffixes in an action id.
	maxSliderID = 64 - len(SliderMinusSuffix)

	sliderDefaultMax  = 100
	sliderDefaultStep = 1
)

const sliderTemplate = "{{" + SliderValueVar + "}}"

// ActionIcons are the symbols an action node may show. The client owns
// the artwork; an unknown name never reaches it.
var ActionIcons = []string{
	"play", "pause", "stop", "next", "previous",
	"heart", "heart-fill", "playlist-add",
	"speaker", "speaker-mute", "shuffle", "move", "group",
	"plus", "minus",
}

var sliderNodeSpec = nodeSpec{props: map[string]propSpec{
	"label":  str(false),
	"value":  num(true),
	"min":    num(false),
	"max":    num(false),
	"step":   num(false),
	"plugin": {kind: kindSliderPlugin, required: true},
}}

// playheadProp is a progress node's `playhead`.
var playheadProp = object(false, map[string]propSpec{
	"position_ms": {kind: kindInt, required: true, min: 0, max: MaxPlayheadMS, hasRange: true},
	"duration_ms": {kind: kindInt, required: true, min: 0, max: MaxPlayheadMS, hasRange: true},
	"playing":     {kind: kindBool, required: true},
	"as_of":       str(true),
})

// validateSliderPlugin checks a slider's `plugin`: a tool of the tile's
// plugin and fixed arguments, of which at least one is the whole template
// {{input.value}}. No other template is filled in, and the value is never
// part of a longer string: it reaches the tool as a number.
func validateSliderPlugin(val interface{}, path string) error {
	obj, ok := val.(map[string]interface{})
	if !ok {
		return verr(path, `must be an object {"tool": ..., "args": {"level": "{{input.value}}"}}`)
	}
	for k := range obj {
		if k != "tool" && k != "args" {
			return verr(path+"."+k, "unknown field (allowed: tool, args)")
		}
	}
	tool, _ := obj["tool"].(string)
	if !pluginWordRe.MatchString(tool) {
		return verr(path+".tool", "must be the name of one of the plugin's tools (lower-case letters, digits and _)")
	}
	args, ok := obj["args"].(map[string]interface{})
	if !ok {
		return verr(path+".args", "is required: give the value to the tool with {{input.value}} as one argument")
	}
	if len(args) > maxListPluginArgs {
		return verr(path+".args", "has %d arguments, at most %d", len(args), maxListPluginArgs)
	}
	uses := 0
	for k, v := range args {
		apath := path + ".args." + k
		if !pluginWordRe.MatchString(k) {
			return verr(apath, "is not an argument name (lower-case letters, digits and _)")
		}
		switch x := v.(type) {
		case string:
			switch {
			case x == sliderTemplate:
				uses++
			case strings.Contains(x, "{{"):
				return verr(apath, "may only be the whole value {{input.value}}: a slider fills in no other template, and never inside other text")
			case len(x) > maxListPluginArgLen:
				return verr(apath, "is longer than %d bytes", maxListPluginArgLen)
			}
		case bool, nil:
		default:
			if _, ok := asNumber(v); !ok {
				return verr(apath, "must be a string, number, true, false or null")
			}
		}
	}
	if uses == 0 {
		return verr(path+".args", "must give the value to the tool: make one argument exactly {{input.value}}")
	}
	return nil
}

// validateSlider checks what the properties of a slider mean together.
func validateSlider(n Node, path string) error {
	id, _ := n["id"].(string)
	if id == "" {
		return verr(path+".id", "is required for \"slider\": the client names the slider by it")
	}
	if len(id) > maxSliderID {
		return verr(path+".id", "is longer than %d characters", maxSliderID)
	}
	s, _ := sliderOf(n)
	switch {
	case s.Max <= s.Min:
		return verr(path+".max", "must be greater than min (%g)", s.Min)
	case s.Step <= 0:
		return verr(path+".step", "must be greater than 0")
	case s.Value < s.Min || s.Value > s.Max:
		return verr(path+".value", "must be between min and max (%g to %g)", s.Min, s.Max)
	}
	return nil
}

// validateProgress checks a progress node's playhead.
func validateProgress(n Node, path string) error {
	ph, ok := n["playhead"].(map[string]interface{})
	if !ok {
		return nil
	}
	asOf, _ := ph["as_of"].(string)
	if _, err := time.Parse(time.RFC3339, asOf); err != nil || !strings.HasSuffix(asOf, "Z") {
		return verr(path+".playhead.as_of", "must be an RFC 3339 time in UTC, such as 2026-01-06T22:40:00Z")
	}
	return nil
}

// Slider is one slider node as the gateway acts on it.
type Slider struct {
	ID, Label             string
	Value, Min, Max, Step float64
	Plugin                ListPluginCall
}

// sliderOf reads a slider node, with the defaults filled in.
func sliderOf(n Node) (Slider, bool) {
	if t, _ := n["type"].(string); t != "slider" {
		return Slider{}, false
	}
	s := Slider{Max: sliderDefaultMax, Step: sliderDefaultStep}
	s.ID, _ = n["id"].(string)
	s.Label, _ = n["label"].(string)
	s.Value, _ = asNumber(n["value"])
	if v, ok := asNumber(n["min"]); ok {
		s.Min = v
	}
	if v, ok := asNumber(n["max"]); ok {
		s.Max = v
	}
	if v, ok := asNumber(n["step"]); ok {
		s.Step = v
	}
	if c := listActionPlugin(n); c != nil {
		s.Plugin = *c
	}
	return s, s.ID != "" && s.Plugin.Tool != ""
}

// FindSlider returns the slider nodeID under root.
func FindSlider(root Node, nodeID string) (Slider, bool) {
	var out Slider
	found := false
	var walk func(n Node, depth int)
	walk = func(n Node, depth int) {
		if n == nil || depth > 64 || found {
			return
		}
		if id, _ := n["id"].(string); id == nodeID {
			if s, ok := sliderOf(n); ok {
				out, found = s, true
				return
			}
		}
		for _, child := range asObjects(n["children"]) {
			walk(child, depth+1)
		}
	}
	walk(root, 0)
	return out, found
}

// Snap is v as the slider takes it: inside its range and on a step
// counted from min.
func (s Slider) Snap(v float64) float64 {
	if !(s.Step > 0) || !(s.Max > s.Min) {
		return s.clamp(v)
	}
	v = s.clamp(v)
	out := s.Min + math.Round((v-s.Min)/s.Step)*s.Step
	if out > s.Max {
		out = s.Min + math.Floor((s.Max-s.Min)/s.Step+1e-9)*s.Step
	}
	return tidy(s.clamp(out))
}

func (s Slider) clamp(v float64) float64 {
	return math.Max(s.Min, math.Min(s.Max, v))
}

// tidy takes the noise of binary fractions off a snapped value, so a step
// of 0.1 gives 0.3 and not 0.30000000000000004.
func tidy(v float64) float64 {
	if math.Abs(v) >= 1e6 {
		return v
	}
	return math.Round(v*1e9) / 1e9
}

// Args is the slider's plugin arguments with value in place of every
// {{input.value}}, as a number.
func (s Slider) Args(value float64) map[string]interface{} {
	out := make(map[string]interface{}, len(s.Plugin.Args))
	for k, v := range s.Plugin.Args {
		if str, ok := v.(string); ok && str == sliderTemplate {
			v = value
		}
		out[k] = v
	}
	return out
}

// bigStep is how far one press of a legacy button moves the slider: a
// twentieth of the range, in whole steps, and at least one step.
func (s Slider) bigStep() float64 {
	big := math.Round((s.Max-s.Min)/20/s.Step) * s.Step
	return math.Max(s.Step, big)
}

// legacyValues are the values the minus and plus buttons of the legacy
// form set.
func (s Slider) legacyValues() (minus, plus float64) {
	big := s.bigStep()
	return tidy(s.clamp(s.Value - big)), tidy(s.clamp(s.Value + big))
}

// SliderStepCall is the plugin call behind actionID when it is one of the
// two buttons a slider under root becomes in the legacy form
// (<slider id>.minus, <slider id>.plus): the slider's call with the fixed
// value that button sets.
func SliderStepCall(root Node, actionID string) (*ListPluginCall, bool) {
	id, minus := strings.CutSuffix(actionID, SliderMinusSuffix)
	plus := false
	if !minus {
		id, plus = strings.CutSuffix(actionID, SliderPlusSuffix)
	}
	if !minus && !plus {
		return nil, false
	}
	s, ok := FindSlider(root, id)
	if !ok {
		return nil, false
	}
	lo, hi := s.legacyValues()
	v := hi
	if minus {
		v = lo
	}
	return &ListPluginCall{Tool: s.Plugin.Tool, Args: s.Args(v)}, true
}

package entities

import (
	"encoding/json"
	"math"
	"strings"
)

// applyState folds one device state message into e. Properties the message
// does not carry keep their previous value (zigbee2mqtt may send partial
// updates); values of the wrong type are ignored.
func applyState(e *z2mEntity, m map[string]any) {
	attrs := e.attrs
	switch e.kind {
	case kindOnOff:
		if v, ok := m[e.stateProp]; ok && e.stateProp != "" {
			if s, ok := onOff(v, e.valueOn, e.valueOff); ok {
				e.state = s
			}
		}
		if f, ok := number(m, e.brightProp); ok {
			attrs["brightness"] = float64(brightnessToPct(f, e.brightMax))
		}
		if f, ok := number(m, e.ctProp); ok {
			if k, ok := miredToKelvin(f); ok {
				attrs["color_temp_k"] = float64(k)
			}
		}
	case kindCover:
		pos, hasPos := number(m, e.posProp)
		if hasPos {
			pos = math.Max(0, math.Min(100, math.Round(pos)))
			attrs["position"] = pos
		}
		state := ""
		if s, ok := m[e.stateProp].(string); ok && e.stateProp != "" {
			switch strings.ToUpper(s) {
			case "OPEN":
				state = "open"
			case "CLOSE", "CLOSED":
				state = "closed"
			}
		}
		if state == "" && hasPos {
			state = "closed"
			if pos > 0 {
				state = "open"
			}
		}
		if mv, ok := m["moving"].(string); ok {
			switch strings.ToUpper(mv) {
			case "UP":
				state = "opening"
			case "DOWN":
				state = "closing"
			}
		}
		if state != "" {
			e.state = state
		}
	case kindLock:
		if v, ok := m[e.stateProp]; ok && e.stateProp != "" {
			if s, ok := onOff(v, e.valueOn, e.valueOff); ok {
				e.state = map[string]string{"on": "locked", "off": "unlocked"}[s]
			}
		}
		if ls, ok := m[e.lockStateProp].(string); ok && e.lockStateProp != "" {
			switch ls {
			case "locked", "unlocked":
				e.state = ls
			case "not_fully_locked":
				e.state = "jammed"
			}
		}
	case kindSensor:
		if f, ok := number(m, e.prop); ok && math.Abs(f) <= maxSensorMagnitude {
			if e.prop == "battery" {
				f = math.Max(0, math.Min(100, math.Round(f)))
			}
			e.state = shortNumber(f)
		}
	case kindBinary:
		if v, ok := m[e.prop]; ok {
			if s, ok := onOff(v, e.valueOn, e.valueOff); ok {
				if e.invert {
					s = map[string]string{"on": "off", "off": "on"}[s]
				}
				e.state = s
			}
		}
	}
	if e.battery {
		if f, ok := number(m, "battery"); ok {
			attrs["battery"] = math.Max(0, math.Min(100, math.Round(f)))
		}
	}
	if f, ok := number(m, "linkquality"); ok {
		attrs["link_quality"] = math.Round(f)
	}
}

// onOff maps a raw value to "on"/"off" by the expose's value_on/value_off.
func onOff(v, on, off any) (string, bool) {
	switch {
	case sameValue(v, on):
		return "on", true
	case sameValue(v, off):
		return "off", true
	}
	return "", false
}

func sameValue(a, b any) bool {
	switch x := a.(type) {
	case string:
		y, ok := b.(string)
		return ok && strings.EqualFold(x, y)
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	}
	return false
}

// number reads m[key] as a finite number. An empty key never matches.
func number(m map[string]any, key string) (float64, bool) {
	if key == "" {
		return 0, false
	}
	v, ok := m[key]
	if !ok {
		return 0, false
	}
	return toFloat(v)
}

// brightnessToPct maps 0..max to 0..100, rounding, so that any non-zero
// raw value stays non-zero.
func brightnessToPct(raw, max float64) int {
	if raw <= 0 || max <= 0 {
		return 0
	}
	if raw >= max {
		return 100
	}
	p := int(math.Round(raw * 100 / max))
	if p < 1 {
		p = 1
	}
	return p
}

// pctToBrightness maps 0..100 to 0..max, rounding, so that any non-zero
// percentage stays non-zero.
func pctToBrightness(pct, max float64) int {
	if pct <= 0 {
		return 0
	}
	if pct >= 100 {
		return int(max)
	}
	r := int(math.Round(pct * max / 100))
	if r < 1 {
		r = 1
	}
	return r
}

// maxSensorMagnitude bounds a sensor reading; anything larger (or NaN or
// Inf, which toFloat already refuses) is dropped and the last value kept.
const maxSensorMagnitude = 1e12

// miredToKelvin converts a reported colour temperature and rounds to the
// nearest 10 K. Readings outside minMired..maxMired are refused.
func miredToKelvin(m float64) (int, bool) {
	if math.IsNaN(m) || m < minMired || m > maxMired {
		return 0, false
	}
	return int(math.Round(1e6/m/10)) * 10, true
}

// kelvinToMired converts and clamps to the device's range, which
// derivePrimary keeps inside minMired..maxMired. k must be positive; the
// caller validated it to minColorTempK..maxColorTempK.
func kelvinToMired(k, min, max float64) int {
	if !(k > 0) || math.IsInf(k, 0) {
		return int(max)
	}
	m := math.Round(1e6 / k)
	return int(math.Max(min, math.Min(max, m)))
}

// decodeObject decodes a JSON object payload. Numbers decode as float64.
func decodeObject(payload []byte) (map[string]any, bool) {
	var m map[string]any
	if json.Unmarshal(payload, &m) != nil || m == nil {
		return nil, false
	}
	return m, true
}

// parseOnline reads an availability payload: "online"/"offline" or
// {"state":"online"}.
func parseOnline(payload []byte) (bool, bool) {
	s := strings.TrimSpace(string(payload))
	if strings.HasPrefix(s, "{") {
		m, ok := decodeObject(payload)
		if !ok {
			return false, false
		}
		s, _ = m["state"].(string)
	}
	switch s {
	case "online":
		return true, true
	case "offline":
		return false, true
	}
	return false, false
}

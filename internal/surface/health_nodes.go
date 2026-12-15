package surface

import (
	"fmt"
	"time"
)

// The scene additions a health page needs, usable by any scene:
//
//   - `rings`: one to three concentric rings, each a value against a goal;
//   - `spans`: stretches of time on labelled lanes (a night's sleep stages);
//   - on `chart`: `kind` "range" (a low-to-high band per point) and
//     `reference` (one horizontal line).
//
// A client says it draws them by declaring surface.health.v1. The others
// are sent a form made of nodes they already know (health_legacy.go). The
// stored scene is never changed.

const (
	maxRings     = 3
	maxSpanLanes = 6
	maxSpans     = 200
	maxSpanTicks = 8
)

var ringsNodeSpec = nodeSpec{props: map[string]propSpec{
	"rings": objects(true, map[string]propSpec{
		"label": str(true),
		"value": num(true),
		"goal":  num(true),
		"unit":  str(false),
		"tone":  tone(),
	}),
	"size": enum("s", "m"),
}}

var spansNodeSpec = nodeSpec{props: map[string]propSpec{
	"lanes": objects(true, map[string]propSpec{
		"id":    {kind: kindID, required: true},
		"label": str(true),
		"tone":  tone(),
	}),
	"from": str(true),
	"to":   str(true),
	"spans": objects(true, map[string]propSpec{
		"lane": {kind: kindID, required: true},
		"from": str(true),
		"to":   str(true),
	}),
	"ticks": {kind: kindStrings},
}}

func validateRings(n Node, path string) error {
	rings, _ := n["rings"].([]interface{})
	if len(rings) < 1 || len(rings) > maxRings {
		return verr(path+".rings", "has %d rings, takes 1 to %d", len(rings), maxRings)
	}
	for i, r := range asObjects(n["rings"]) {
		rpath := fmt.Sprintf("%s.rings[%d]", path, i)
		if v, _ := asNumber(r["value"]); v < 0 {
			return verr(rpath+".value", "must not be negative")
		}
		if g, _ := asNumber(r["goal"]); g < 0 {
			return verr(rpath+".goal", "must not be negative")
		}
	}
	return nil
}

func spanTime(v interface{}, path string) (time.Time, error) {
	s, _ := v.(string)
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, verr(path, "must be an RFC 3339 time with an offset, like 2026-01-06T22:40:00-08:00")
	}
	return t, nil
}

func validateSpans(n Node, path string) error {
	lanes := asObjects(n["lanes"])
	if len(lanes) < 1 || len(lanes) > maxSpanLanes {
		return verr(path+".lanes", "has %d lanes, takes 1 to %d", len(lanes), maxSpanLanes)
	}
	known := map[string]struct{}{}
	for i, l := range lanes {
		id, _ := l["id"].(string)
		if _, dup := known[id]; dup {
			return verr(fmt.Sprintf("%s.lanes[%d].id", path, i), "duplicate lane id %q", id)
		}
		known[id] = struct{}{}
	}
	from, err := spanTime(n["from"], path+".from")
	if err != nil {
		return err
	}
	to, err := spanTime(n["to"], path+".to")
	if err != nil {
		return err
	}
	if !to.After(from) {
		return verr(path+".to", "must be after from")
	}
	spans := asObjects(n["spans"])
	if len(spans) > maxSpans {
		return verr(path+".spans", "has %d spans, limit is %d; merge neighbours on the same lane", len(spans), maxSpans)
	}
	for i, sp := range spans {
		spath := fmt.Sprintf("%s.spans[%d]", path, i)
		lane, _ := sp["lane"].(string)
		if _, ok := known[lane]; !ok {
			return verr(spath+".lane", "names no lane (%q)", lane)
		}
		a, err := spanTime(sp["from"], spath+".from")
		if err != nil {
			return err
		}
		b, err := spanTime(sp["to"], spath+".to")
		if err != nil {
			return err
		}
		if b.Before(a) {
			return verr(spath+".to", "must not be before from")
		}
	}
	if ticks, _ := n["ticks"].([]interface{}); len(ticks) > maxSpanTicks {
		return verr(path+".ticks", "has %d labels, limit is %d", len(ticks), maxSpanTicks)
	}
	return nil
}

// validateChart checks what the property table cannot: a range series
// carries low and high of one length, any other series carries values.
func validateChart(n Node, path string) error {
	kind, _ := n["kind"].(string)
	for i, s := range asObjects(n["series"]) {
		spath := fmt.Sprintf("%s.series[%d]", path, i)
		values, hasValues := s["values"].([]interface{})
		low, hasLow := s["low"].([]interface{})
		high, hasHigh := s["high"].([]interface{})
		if kind != "range" {
			if hasLow || hasHigh {
				return verr(spath, `low and high are for kind "range"`)
			}
			if !hasValues {
				return verr(spath+".values", "is required")
			}
			continue
		}
		if !hasLow || !hasHigh {
			return verr(spath, `a "range" series needs low and high`)
		}
		if len(low) != len(high) {
			return verr(spath+".high", "has %d values, low has %d", len(high), len(low))
		}
		if hasValues && len(values) != len(low) {
			return verr(spath+".values", "has %d values, low has %d", len(values), len(low))
		}
		for j := range low {
			lo, _ := asNumber(low[j])
			hi, _ := asNumber(high[j])
			if hi < lo {
				return verr(fmt.Sprintf("%s.high[%d]", spath, j), "is below low")
			}
		}
	}
	return nil
}

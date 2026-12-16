package surface

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// Property validation by kind, for the validator in schema.go. Each kind's
// own rules live here; the entity, mqtt and list kinds call into
// entity_node.go, action_mqtt.go and list_node.go.

func (v *validator) prop(ps propSpec, val interface{}, path string) error {
	switch ps.kind {
	case kindString:
		s, ok := val.(string)
		if !ok {
			return verr(path, "must be a string")
		}
		return v.strLen(s, path)
	case kindText:
		s, ok := val.(string)
		if !ok {
			return verr(path, "must be a string")
		}
		limit := v.lim.MaxTextLen
		if limit <= 0 {
			limit = v.lim.MaxStringLen
		}
		if n := len([]rune(s)); n > limit {
			return verr(path, "is %d characters, limit is %d; split it across nodes or shorten it", n, limit)
		}
	case kindHTML:
		s, ok := val.(string)
		if !ok {
			return verr(path, "must be a string")
		}
		limit := v.lim.MaxHTMLLen
		if limit <= 0 {
			limit = v.lim.MaxTextLen
		}
		if n := len([]rune(s)); n > limit {
			return verr(path, "is %d characters, limit is %d; shorten the markup or split it across html nodes", n, limit)
		}
		if strings.TrimSpace(s) == "" {
			return verr(path, "is empty")
		}
	case kindID:
		s, ok := val.(string)
		if !ok || !ValidID(s) {
			return verr(path, "must match [A-Za-z0-9][A-Za-z0-9_.-]{0,63}")
		}
	case kindLink:
		s, ok := val.(string)
		if !ok || !ValidLink(s) {
			return verr(path, "must be a full http:// or https:// address")
		}
	case kindMQTT:
		return validateActionMQTT(val, path)
	case kindEntity:
		return validateEntityRef(val, path)
	case kindCamera:
		return validateCameraRef(val, path)
	case kindFlapCells:
		return validateFlapCells(val, path)
	case kindSource:
		return validateSource(val, path)
	case kindListFlags:
		return validateListFlags(val, path)
	case kindListRef:
		return validateListRef(val, path)
	case kindListMQTT:
		return validateListMQTT(val, path)
	case kindListChain:
		return validateListChain(val, path)
	case kindListPlugin:
		return validateListPlugin(val, path)
	case kindListIcons:
		return validateListIcons(val, path)
	case kindListOptions:
		return validateListOptions(val, path)
	case kindListInput:
		return validateListInput(val, path)
	case kindListCompose:
		return validateListCompose(val, path)
	case kindActionPlugin:
		return validateActionPlugin(val, path)
	case kindListSheet:
		return validateListSheet(val, path)
	case kindListInputText:
		return validateListInputText(val, path)
	case kindForm:
		return validateForm(val, path)
	case kindFlapCompose:
		return validateFlapCompose(val, path)
	case kindSliderPlugin:
		return validateSliderPlugin(val, path)
	case kindBool:
		if _, ok := val.(bool); !ok {
			return verr(path, "must be true or false")
		}
	case kindNumber:
		f, ok := asNumber(val)
		if !ok {
			return verr(path, "must be a finite number")
		}
		if ps.hasRange && (f < ps.min || f > ps.max) {
			return verr(path, "must be between %g and %g", ps.min, ps.max)
		}
	case kindInt:
		f, ok := asNumber(val)
		if !ok || f != math.Trunc(f) || f < ps.min || f > ps.max {
			return verr(path, "must be a whole number from %g to %g", ps.min, ps.max)
		}
	case kindEnum:
		s, ok := val.(string)
		if !ok || !contains(ps.enum, s) {
			return verr(path, "must be one of: %s", strings.Join(ps.enum, ", "))
		}
	case kindNumbers:
		arr, ok := val.([]interface{})
		if !ok {
			return verr(path, "must be an array of numbers")
		}
		if len(arr) > v.lim.MaxNumbers {
			return verr(path, "has %d values, limit is %d; downsample first", len(arr), v.lim.MaxNumbers)
		}
		for i, x := range arr {
			if _, ok := asNumber(x); !ok {
				return verr(fmt.Sprintf("%s[%d]", path, i), "must be a finite number")
			}
		}
	case kindStrings:
		arr, ok := val.([]interface{})
		if !ok {
			return verr(path, "must be an array of strings")
		}
		if len(arr) > v.lim.MaxItems {
			return verr(path, "has %d entries, limit is %d", len(arr), v.lim.MaxItems)
		}
		for i, x := range arr {
			s, ok := x.(string)
			if !ok {
				return verr(fmt.Sprintf("%s[%d]", path, i), "must be a string")
			}
			if err := v.strLen(s, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case kindRows:
		arr, ok := val.([]interface{})
		if !ok {
			return verr(path, "must be an array of rows (each an array of strings)")
		}
		if len(arr) > v.lim.MaxItems {
			return verr(path, "has %d rows, limit is %d", len(arr), v.lim.MaxItems)
		}
		for i, r := range arr {
			if err := v.prop(propSpec{kind: kindStrings}, r, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case kindObject:
		obj, ok := val.(map[string]interface{})
		if !ok {
			return verr(path, "must be an object")
		}
		for k, iv := range obj {
			ips, known := ps.item[k]
			if !known {
				return verr(path+"."+k, "unknown field (allowed: %s)", keysOf(ps.item))
			}
			if err := v.prop(ips, iv, path+"."+k); err != nil {
				return err
			}
		}
		for k, ips := range ps.item {
			if _, present := obj[k]; ips.required && !present {
				return verr(path+"."+k, "is required")
			}
		}
	case kindObjects:
		arr, ok := val.([]interface{})
		if !ok {
			return verr(path, "must be an array of objects")
		}
		if len(arr) > v.lim.MaxItems {
			return verr(path, "has %d entries, limit is %d", len(arr), v.lim.MaxItems)
		}
		for i, x := range arr {
			obj, ok := x.(map[string]interface{})
			ipath := fmt.Sprintf("%s[%d]", path, i)
			if !ok {
				return verr(ipath, "must be an object")
			}
			for k, iv := range obj {
				ips, known := ps.item[k]
				if !known {
					return verr(ipath+"."+k, "unknown field (allowed: %s)", keysOf(ps.item))
				}
				if err := v.prop(ips, iv, ipath+"."+k); err != nil {
					return err
				}
			}
			for k, ips := range ps.item {
				if ips.required {
					if _, present := obj[k]; !present {
						return verr(ipath+"."+k, "is required")
					}
				}
			}
		}
	}
	return nil
}

func (v *validator) strLen(s, path string) error {
	if n := len([]rune(s)); n > v.lim.MaxStringLen {
		return verr(path, "is %d characters, limit is %d", n, v.lim.MaxStringLen)
	}
	return nil
}

func asNumber(val interface{}) (float64, bool) {
	var f float64
	switch x := val.(type) {
	case float64:
		f = x
	case float32:
		f = float64(x)
	case int:
		f = float64(x)
	case int64:
		f = float64(x)
	default:
		return 0, false
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func keysOf(m map[string]propSpec) string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}

package configui

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"conduit/internal/config"
)

// Snapshot is the config as the editor shows it. Both documents are
// redacted: a literal secret is config.RedactedValue, a ${VAR} reference
// is kept (it names the secret, it is not one).
type Snapshot struct {
	// Path of the config file, for display.
	Path string
	// Raw is the config file's own content: what the owner set.
	Raw map[string]interface{}
	// Effective is the parsed config with defaults applied. The editor
	// reads it only for keys Raw does not set, and for which list elements
	// exist.
	Effective map[string]interface{}
	// Locked returns why the key at path cannot be changed from this
	// editor ("" = editable). Nil = nothing is locked.
	Locked func(path []string) string
	// Live reports whether a change to the key applies without a restart.
	// Nil = every change needs a restart.
	Live func(path []string) bool
	// Notice is shown under the title (e.g. the file has unapproved edits).
	Notice string
	// Source names the backend in the title: "running gateway" or "file".
	Source string
}

// NewSnapshot builds a snapshot from a config file's bytes and its parsed
// form.
func NewSnapshot(path string, data []byte, cfg *config.Config) (*Snapshot, error) {
	var raw map[string]interface{}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	refs := map[string]string{}
	collectRefs(raw, "", nil, refs)
	red, err := config.Redacted(raw)
	if err != nil {
		return nil, err
	}
	rawRed, _ := red.(map[string]interface{})
	restoreRefs(rawRed, nil, refs)

	s := &Snapshot{Path: path, Raw: rawRed}
	if cfg != nil {
		eff, err := config.Redacted(cfg)
		if err != nil {
			return nil, err
		}
		s.Effective, _ = eff.(map[string]interface{})
	} else {
		// The file does not load: lay the form out from what it holds.
		s.Effective = rawRed
	}
	return s, nil
}

// collectRefs records every string under a secret key that is exactly one
// ${VAR} reference, by its position in the document.
func collectRefs(v interface{}, key string, pos []string, out map[string]string) {
	switch t := v.(type) {
	case map[string]interface{}:
		for k, c := range t {
			collectRefs(c, k, append(clone(pos), k), out)
		}
	case []interface{}:
		for i, c := range t {
			collectRefs(c, key, append(clone(pos), strconv.Itoa(i)), out)
		}
	case string:
		if config.IsSecretKey(key) && config.IsEnvPlaceholder(t) {
			out[strings.Join(pos, "\x00")] = t
		}
	}
}

func restoreRefs(v interface{}, pos []string, refs map[string]string) {
	switch t := v.(type) {
	case map[string]interface{}:
		for k, c := range t {
			p := append(clone(pos), k)
			if ref, ok := refs[strings.Join(p, "\x00")]; ok {
				t[k] = ref
				continue
			}
			restoreRefs(c, p, refs)
		}
	case []interface{}:
		for i, c := range t {
			p := append(clone(pos), strconv.Itoa(i))
			if ref, ok := refs[strings.Join(p, "\x00")]; ok {
				t[i] = ref
				continue
			}
			restoreRefs(c, p, refs)
		}
	}
}

// lookup resolves a canonical path in a generic JSON document. A list
// segment selects the element with that "name", else that index.
func lookup(doc map[string]interface{}, path []string) (interface{}, bool) {
	var cur interface{} = doc
	for _, seg := range path {
		switch t := cur.(type) {
		case map[string]interface{}:
			v, ok := t[seg]
			if !ok {
				return nil, false
			}
			cur = v
		case []interface{}:
			idx := -1
			for i, it := range t {
				if m, ok := it.(map[string]interface{}); ok {
					if n, _ := m["name"].(string); n == seg {
						idx = i
						break
					}
				}
			}
			if idx < 0 {
				n, err := strconv.Atoi(seg)
				if err != nil || n < 0 || n >= len(t) {
					return nil, false
				}
				idx = n
			}
			cur = t[idx]
		default:
			return nil, false
		}
	}
	return cur, cur != nil
}

// edit is one pending change.
type edit struct {
	field *Field
	value interface{} // new JSON value; ignored when del
	del   bool        // remove the key (back to its default)
}

// parseInput turns the text typed for f into a JSON value. del means the
// key is removed: empty input resets a field to its default.
func parseInput(f *Field, text string) (value interface{}, del bool, err error) {
	trim := strings.TrimSpace(text)
	switch f.Kind {
	case KindList:
		items := []interface{}{}
		for _, line := range strings.Split(text, "\n") {
			if s := strings.TrimSpace(line); s != "" {
				items = append(items, s)
			}
		}
		return items, false, nil
	case KindJSON:
		if trim == "" {
			return nil, true, nil
		}
		var v interface{}
		if err := json.Unmarshal([]byte(trim), &v); err != nil {
			return nil, false, fmt.Errorf("not valid JSON: %v", err)
		}
		if v == nil {
			return nil, true, nil
		}
		return v, false, nil
	}
	if trim == "" {
		return nil, true, nil
	}
	switch f.Kind {
	case KindInt:
		n, err := strconv.ParseInt(trim, 10, 64)
		if err != nil {
			return nil, false, fmt.Errorf("%q is not a whole number", trim)
		}
		return float64(n), false, nil
	case KindFloat:
		n, err := strconv.ParseFloat(trim, 64)
		if err != nil {
			return nil, false, fmt.Errorf("%q is not a number", trim)
		}
		return n, false, nil
	case KindDuration:
		if _, err := time.ParseDuration(trim); err != nil {
			return nil, false, fmt.Errorf("%q is not a duration; use a form like 30s, 5m or 1h30m", trim)
		}
		return trim, false, nil
	case KindSecret:
		if !config.IsEnvPlaceholder(trim) {
			return nil, false, fmt.Errorf("a secret is set as a reference like ${MY_API_KEY}; put the value in the environment or the secrets file")
		}
		return trim, false, nil
	case KindBool:
		switch strings.ToLower(trim) {
		case "true", "on", "yes":
			return true, false, nil
		case "false", "off", "no":
			return false, false, nil
		}
		return nil, false, fmt.Errorf("%q is not on or off", trim)
	}
	return trim, false, nil
}

// editText is the text an editor starts with for value v of f.
func editText(f *Field, v interface{}) string {
	if v == nil {
		return ""
	}
	switch f.Kind {
	case KindList:
		items, _ := v.([]interface{})
		lines := make([]string, 0, len(items))
		for _, it := range items {
			lines = append(lines, fmt.Sprint(it))
		}
		return strings.Join(lines, "\n")
	case KindJSON:
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return ""
		}
		return string(b)
	}
	return scalarText(v)
}

func scalarText(v interface{}) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		if t {
			return "on"
		}
		return "off"
	case nil:
		return ""
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// displayText is a one-line rendering of v for a field's control.
func displayText(f *Field, v interface{}) string {
	switch f.Kind {
	case KindList:
		items, _ := v.([]interface{})
		if len(items) == 0 {
			return "(empty)"
		}
		parts := make([]string, 0, len(items))
		for _, it := range items {
			parts = append(parts, fmt.Sprint(it))
		}
		return fmt.Sprintf("%d: %s", len(items), strings.Join(parts, ", "))
	case KindJSON:
		switch t := v.(type) {
		case []interface{}:
			return fmt.Sprintf("%d %s", len(t), plural(len(t), "element"))
		case map[string]interface{}:
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			if len(keys) == 0 {
				return "{}"
			}
			return fmt.Sprintf("%d %s: %s", len(keys), plural(len(keys), "key"), strings.Join(keys, ", "))
		}
		b, _ := json.Marshal(v)
		return string(b)
	case KindSecret:
		if s, _ := v.(string); s == config.RedactedValue {
			return "•••••• (set in the file)"
		}
	}
	return scalarText(v)
}

func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

// BuildPatch turns pending edits into an update patch (config.FlattenPatch
// form: nested objects, null deletes). raw is the snapshot's Raw document:
// an edited JSON object is diffed against it, so untouched keys (redacted
// secrets among them) are left alone and removed keys are deleted.
func BuildPatch(edits []edit, raw map[string]interface{}) map[string]interface{} {
	patch := map[string]interface{}{}
	for _, e := range edits {
		var v interface{}
		if !e.del {
			v = e.value
			if nm, ok := v.(map[string]interface{}); ok && len(nm) > 0 {
				if old, found := lookup(raw, e.field.Path); found {
					if om, ok := old.(map[string]interface{}); ok {
						d := diffMap(om, nm)
						if len(d) == 0 {
							continue
						}
						v = d
					}
				}
			}
		}
		cur := patch
		for _, seg := range e.field.Path[:len(e.field.Path)-1] {
			next, ok := cur[seg].(map[string]interface{})
			if !ok {
				next = map[string]interface{}{}
				cur[seg] = next
			}
			cur = next
		}
		cur[e.field.Path[len(e.field.Path)-1]] = v
	}
	return patch
}

// diffMap is the merge patch from old to next: changed and new keys, null
// for removed ones, nested objects diffed the same way.
func diffMap(old, next map[string]interface{}) map[string]interface{} {
	out := map[string]interface{}{}
	for k, nv := range next {
		ov, had := old[k]
		if had && reflect.DeepEqual(ov, nv) {
			continue
		}
		om, oIsMap := ov.(map[string]interface{})
		nm, nIsMap := nv.(map[string]interface{})
		if had && oIsMap && nIsMap && len(nm) > 0 {
			if d := diffMap(om, nm); len(d) > 0 {
				out[k] = d
			}
			continue
		}
		out[k] = nv
	}
	for k := range old {
		if _, ok := next[k]; !ok {
			out[k] = nil
		}
	}
	return out
}

package config

import (
	"fmt"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
)

var configType = reflect.TypeOf(Config{})

// lintWalker walks the file's tree next to the Config type.
type lintWalker struct {
	add   func(LintFinding)
	lines map[string]int // known key path -> line
	// envKnown: the environment is what the server would see (secrets_file
	// loaded), so an unset ${VAR} can be reported.
	envKnown bool
	// typeErrs: report JSON type mismatches. Only when encoding/json itself
	// refused the file; otherwise a mismatch here would be this walker's
	// mistake, not the file's.
	typeErrs  bool
	typeFound int
	inactive  []string
}

// envExpandedMaps are the free-form maps Parse expands ${VAR} in
// (expandEnvMaps); their values carry no struct tags.
var envExpandedMaps = regexp.MustCompile(`^(channels\[\d+\]\.config|tools\.services)$`)

func (w *lintWalker) walk(n *lintNode, t reflect.Type, tag reflect.StructTag, path string, envMap bool) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if n.kind == lintNull || customDecoding(t) {
		return
	}
	switch t.Kind() {
	case reflect.Interface:
		if envMap {
			w.envInFreeForm(n, path)
		}
	case reflect.Struct:
		if !w.want(n, lintObject, path) {
			return
		}
		fields := lintFields(t)
		_, hasEnabled := fields["enabled"]
		for _, k := range n.keys {
			p := lintJoin(path, k.name)
			f, ok := fields[k.name]
			if !ok {
				for name, cand := range fields { // encoding/json matches case-insensitively too
					if strings.EqualFold(name, k.name) {
						f, ok = cand, true
						break
					}
				}
			}
			if !ok {
				w.unknown(k, p, fields)
				continue
			}
			w.lines[p] = k.line
			w.dead(k, p)
			w.walk(k.val, f.Type, f.Tag, p, envExpandedMaps.MatchString(p))
			if hasEnabled && k.name == "enabled" && k.val.kind == lintBool && k.val.str != "true" && len(n.keys) > 1 && path != "" {
				w.inactive = append(w.inactive, path)
			}
		}
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 { // []byte is a base64 string
			return
		}
		if !w.want(n, lintArray, path) {
			return
		}
		for i, it := range n.items {
			// Parse expands ${VAR} in tagged string fields only, never in
			// the elements of a list: the tag does not carry over.
			w.walk(it, t.Elem(), "", fmt.Sprintf("%s[%d]", path, i), envMap)
		}
	case reflect.Map:
		if !w.want(n, lintObject, path) {
			return
		}
		for _, k := range n.keys {
			w.walk(k.val, t.Elem(), "", lintJoin(path, k.name), envMap)
		}
	case reflect.String:
		if !w.want(n, lintString, path) {
			return
		}
		w.envRefs(n, path, envMap || hasCfgFlag(tag, "env"))
	case reflect.Bool:
		w.want(n, lintBool, path)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		w.want(n, lintNumber, path)
	}
}

func (w *lintWalker) want(n *lintNode, kind lintKind, path string) bool {
	if n.kind == kind {
		return true
	}
	if w.typeErrs {
		w.typeFound++
		w.add(LintFinding{Severity: LintError, Code: LintType, Path: path, Line: n.line,
			Message: fmt.Sprintf("expected %s, found %s; the gateway cannot load this file", kind, n.kind)})
	}
	return false
}

func (w *lintWalker) unknown(k lintKey, path string, fields map[string]reflect.StructField) {
	f := LintFinding{Severity: LintWarning, Code: LintUnknownKey, Path: path, Line: k.line,
		Message: "unknown key: ignored when the config loads (a typo, or a key this version no longer has)",
		Fix:     "remove it"}
	if near := nearestKey(k.name, fields); near != "" {
		f.Message = fmt.Sprintf("unknown key: ignored when the config loads; did you mean %q?", near)
		f.Fix = "rename it to " + near
	}
	w.add(f)
}

// envRefs judges the ${VAR} references of one string value.
func (w *lintWalker) envRefs(n *lintNode, path string, expanded bool) {
	if !strings.Contains(n.str, "${") {
		return
	}
	for _, m := range envRefPattern.FindAllStringSubmatch(n.str, -1) {
		name := m[2]
		switch {
		case m[1] != "": // $${NAME}: an escape, the literal text is wanted
		case !expanded:
			w.add(LintFinding{Severity: LintWarning, Code: LintEnvLiteral, Path: path, Line: n.line,
				Message: fmt.Sprintf("${%s} is not expanded in this key: the gateway uses the literal text", name),
				Fix:     "write the value itself here"})
		case w.envKnown && m[3] == "" && os.Getenv(name) == "":
			w.add(LintFinding{Severity: LintWarning, Code: LintEnvUnset, Path: path, Line: n.line,
				Message: fmt.Sprintf("${%s} is unset here (this shell's environment and secrets_file): the value is empty unless the gateway's own environment sets it", name)})
		}
	}
}

func (w *lintWalker) envInFreeForm(n *lintNode, path string) {
	switch n.kind {
	case lintString:
		w.envRefs(n, path, true)
	case lintObject:
		for _, k := range n.keys {
			w.envInFreeForm(k.val, lintJoin(path, k.name))
		}
	case lintArray:
		for i, it := range n.items {
			w.envInFreeForm(it, fmt.Sprintf("%s[%d]", path, i))
		}
	}
}

// lintFields maps a struct's JSON names to its fields, embedded structs
// flattened as encoding/json does (jsonFields, with the tags kept).
func lintFields(t reflect.Type) map[string]reflect.StructField {
	out := map[string]reflect.StructField{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if f.Anonymous && name == "" {
			ft := f.Type
			for ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				for k, v := range lintFields(ft) {
					if _, dup := out[k]; !dup {
						out[k] = v
					}
				}
				continue
			}
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		out[name] = f
	}
	return out
}

// nearestKey returns the sibling key closest to name when it is close
// enough to be a typo, else "".
func nearestKey(name string, fields map[string]reflect.StructField) string {
	names := make([]string, 0, len(fields))
	for k := range fields {
		names = append(names, k)
	}
	sort.Strings(names)
	best, bestD := "", 3
	if len(name) < 5 {
		bestD = 2
	}
	for _, k := range names {
		if d := editDistance(strings.ToLower(name), strings.ToLower(k)); d < bestD {
			best, bestD = k, d
		}
	}
	return best
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

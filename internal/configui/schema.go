// Package configui is the terminal config editor: a schema of every config
// key built by reflection over config.Config, a multi-column BubbleTea
// form over that schema, and the backends that validate and save an edit
// (the running gateway, or the config file for `conduit config edit`).
//
// The schema is derived, not written: a key added to a config struct shows
// up in the form with no change here. What reflection cannot know (the
// choices of an enum, a field's help text) comes from the `validate:"enum="`
// tag, the overlay in schema_meta.go and the generated docs_gen.go.
package configui

import (
	"encoding/json"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"conduit/internal/config"
)

// Kind is how a field is edited.
type Kind int

const (
	KindString   Kind = iota // one line of text
	KindSecret               // a ${VAR} reference; a literal is never shown or accepted
	KindBool                 // on / off
	KindInt                  // whole number
	KindFloat                // number
	KindDuration             // Go duration string ("30s", "5m")
	KindEnum                 // one of Options
	KindList                 // list of strings, one per line
	KindJSON                 // anything else, edited as JSON
)

func (k Kind) String() string {
	switch k {
	case KindSecret:
		return "secret reference"
	case KindBool:
		return "switch"
	case KindInt:
		return "whole number"
	case KindFloat:
		return "number"
	case KindDuration:
		return "duration"
	case KindEnum:
		return "choice"
	case KindList:
		return "list"
	case KindJSON:
		return "JSON"
	}
	return "text"
}

// Field is one editable config key.
type Field struct {
	Path    []string // canonical key path; array elements by name, else index
	Label   string
	Kind    Kind
	Options []string // KindEnum choices; for KindString, suggestions
	Doc     string   // help text from the struct's source comment
	// Wide fields (lists, JSON) take a whole row of the grid.
	Wide bool
}

// Key is the dotted path ("ai.providers.z-ai.model").
func (f *Field) Key() string { return config.JoinPath(f.Path) }

// Group is a titled block of fields: one config object.
type Group struct {
	Title  string
	Path   []string
	Fields []*Field
}

// Section is one top-level config key (or "General" for top-level scalars).
type Section struct {
	Key    string
	Title  string
	Groups []*Group
}

// FieldCount is the number of fields in the section.
func (s *Section) FieldCount() int {
	n := 0
	for _, g := range s.Groups {
		n += len(g.Fields)
	}
	return n
}

const generalKey = ""

var (
	unmarshalerType = reflect.TypeOf((*json.Unmarshaler)(nil)).Elem()
	durationType    = reflect.TypeOf(config.Duration(0))
	stdDurationType = reflect.TypeOf(time.Duration(0))
)

// BuildSchema lays out every key of the config. effective is the parsed
// config as generic JSON (it decides which array elements exist); nil
// gives the schema of an empty config.
func BuildSchema(effective map[string]interface{}) []*Section {
	b := &builder{}
	general := &Section{Key: generalKey, Title: "General"}
	gg := &Group{Title: "Gateway"}
	general.Groups = []*Group{gg}
	sections := []*Section{general}

	t := reflect.TypeOf(config.Config{})
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		name, ok := jsonName(sf)
		if !ok {
			continue
		}
		path := []string{name}
		var val interface{}
		if effective != nil {
			val = effective[name]
		}
		sec := &Section{Key: name, Title: titleFor(name)}
		if f := b.leaf(t, sf, path); f != nil {
			if f.Kind == KindJSON && indirect(sf.Type).Kind() == reflect.Struct {
				// A whole section with its own JSON decoding: one field.
				f.Label = "All of " + sec.Title + " (JSON)"
				sec.Groups = []*Group{{Title: "Settings", Path: clone(path), Fields: []*Field{f}}}
				sections = append(sections, sec)
				continue
			}
			gg.Fields = append(gg.Fields, f)
			continue
		}
		b.sec = sec
		b.container(sf.Type, path, val, 0)
		if len(sec.Groups) > 0 {
			sections = append(sections, sec)
		}
	}
	sort.SliceStable(sections[1:], func(i, j int) bool {
		return sections[1+i].Title < sections[1+j].Title
	})
	providers := providerNames(effective)
	for _, s := range sections {
		for _, g := range s.Groups {
			// Narrow fields first, so they fill the grid; lists and JSON
			// take whole rows below them.
			sort.SliceStable(g.Fields, func(i, j int) bool { return !g.Fields[i].Wide && g.Fields[j].Wide })
			for _, f := range g.Fields {
				if k := f.Key(); (k == "ai.default_provider" || k == "ai.vision.provider") && len(providers) > 0 {
					f.Kind, f.Options = KindEnum, providers
				}
			}
		}
	}
	return sections
}

type builder struct{ sec *Section }

const maxDepth = 8

// container expands a struct, pointer to struct or slice of structs at
// path into groups of the current section.
func (b *builder) container(t reflect.Type, path []string, val interface{}, depth int) {
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if depth > maxDepth {
		return
	}
	switch t.Kind() {
	case reflect.Struct:
		obj, _ := val.(map[string]interface{})
		g := &Group{Title: groupTitle(path), Path: clone(path)}
		b.sec.Groups = append(b.sec.Groups, g)
		type sub struct {
			t    reflect.Type
			path []string
			val  interface{}
		}
		var subs []sub
		b.structFields(t, path, obj, g, func(st reflect.Type, sp []string, sv interface{}) {
			subs = append(subs, sub{st, sp, sv})
		})
		if len(g.Fields) == 0 {
			b.sec.Groups = removeGroup(b.sec.Groups, g)
		}
		for _, s := range subs {
			b.container(s.t, s.path, s.val, depth+1)
		}
	case reflect.Slice:
		// A list of objects: the whole list as JSON (to add or remove
		// elements), then one group per element that exists.
		g := &Group{Title: groupTitle(path), Path: clone(path)}
		g.Fields = []*Field{{
			Path: clone(path), Label: "All " + labelFor(path[len(path)-1]) + " (add or remove)",
			Kind: KindJSON, Wide: true,
			Doc: "The whole list as JSON. Edit it to add or remove an element; change one element's settings in its own block below.",
		}}
		b.sec.Groups = append(b.sec.Groups, g)
		items, _ := val.([]interface{})
		for i, it := range items {
			b.container(t.Elem(), append(clone(path), itemSeg(items, i)), it, depth+1)
		}
	}
}

// structFields adds t's leaf fields to g and reports its nested containers.
func (b *builder) structFields(t reflect.Type, path []string, obj map[string]interface{}, g *Group, nested func(reflect.Type, []string, interface{})) {
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		if sf.Anonymous && sf.Tag.Get("json") == "" {
			et := sf.Type
			for et.Kind() == reflect.Ptr {
				et = et.Elem()
			}
			if et.Kind() == reflect.Struct {
				b.structFields(et, path, obj, g, nested)
			}
			continue
		}
		name, ok := jsonName(sf)
		if !ok {
			continue
		}
		p := append(clone(path), name)
		if f := b.leaf(t, sf, p); f != nil {
			g.Fields = append(g.Fields, f)
			continue
		}
		nested(sf.Type, p, obj[name])
	}
}

// leaf returns the field for a struct member edited as one value, or nil
// when it is a container (struct or list of structs).
func (b *builder) leaf(owner reflect.Type, sf reflect.StructField, path []string) *Field {
	t := sf.Type
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	name := path[len(path)-1]
	f := &Field{Path: clone(path), Label: labelFor(name), Doc: docFor(owner, sf.Name)}
	switch {
	case t == durationType:
		f.Kind = KindDuration
	case reflect.PointerTo(t).Implements(unmarshalerType) || t.Implements(unmarshalerType):
		f.Kind, f.Wide = KindJSON, true
	case t == stdDurationType:
		f.Kind = KindInt
		if f.Doc == "" {
			f.Doc = "Nanoseconds."
		}
	case t.Kind() == reflect.Bool:
		f.Kind = KindBool
	case t.Kind() >= reflect.Int && t.Kind() <= reflect.Uint64:
		f.Kind = KindInt
	case t.Kind() == reflect.Float32 || t.Kind() == reflect.Float64:
		f.Kind = KindFloat
	case t.Kind() == reflect.String:
		f.Kind = KindString
		if config.IsSecretKey(name) {
			f.Kind = KindSecret
		}
	case t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.String:
		f.Kind, f.Wide = KindList, true
	case t.Kind() == reflect.Struct:
		return nil
	case t.Kind() == reflect.Slice && elemIsStruct(t):
		return nil
	default:
		f.Kind, f.Wide = KindJSON, true
	}
	if opts := enumFor(sf, path); len(opts) > 0 && f.Kind == KindString {
		f.Kind, f.Options = KindEnum, opts
	}
	return f
}

func elemIsStruct(t reflect.Type) bool {
	e := t.Elem()
	for e.Kind() == reflect.Ptr {
		e = e.Elem()
	}
	return e.Kind() == reflect.Struct && !reflect.PointerTo(e).Implements(unmarshalerType)
}

// jsonName is the field's JSON key; false for unexported and "-" fields.
func jsonName(sf reflect.StructField) (string, bool) {
	if !sf.IsExported() {
		return "", false
	}
	tag := sf.Tag.Get("json")
	if tag == "-" {
		return "", false
	}
	name := strings.Split(tag, ",")[0]
	if name == "" {
		name = sf.Name
	}
	return name, true
}

// itemSeg names element i of a list the way config.Document does: by its
// "name" when it has one that no other element shares, else by index.
func itemSeg(items []interface{}, i int) string {
	name := func(v interface{}) string {
		m, _ := v.(map[string]interface{})
		s, _ := m["name"].(string)
		return s
	}
	n := name(items[i])
	if n == "" || strings.Contains(n, ".") {
		return strconv.Itoa(i)
	}
	if _, err := strconv.Atoi(n); err == nil {
		return strconv.Itoa(i)
	}
	for j := range items {
		if j != i && name(items[j]) == n {
			return strconv.Itoa(i)
		}
	}
	return n
}

func indirect(t reflect.Type) reflect.Type {
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	return t
}

func clone(p []string) []string { return append([]string(nil), p...) }

func removeGroup(gs []*Group, g *Group) []*Group {
	for i := range gs {
		if gs[i] == g {
			return append(gs[:i], gs[i+1:]...)
		}
	}
	return gs
}

// groupTitle renders a group's path below its section: "providers › z-ai".
func groupTitle(path []string) string {
	if len(path) <= 1 {
		return "Settings"
	}
	parts := make([]string, 0, len(path)-1)
	for _, p := range path[1:] {
		parts = append(parts, p)
	}
	return strings.Join(parts, " › ")
}

var acronyms = map[string]string{
	"ai": "AI", "ssh": "SSH", "tui": "TUI", "mqtt": "MQTT", "tls": "TLS", "mcp": "MCP",
	"stt": "STT", "url": "URL", "id": "ID", "api": "API", "ttl": "TTL", "fts": "FTS",
	"ws": "WS", "ip": "IP", "usd": "USD", "ha": "HA", "oauth": "OAuth", "http": "HTTP",
	"acme": "ACME", "json": "JSON", "llm": "LLM", "ltm": "LTM", "rem": "REM", "dlq": "DLQ",
	"cpu": "CPU", "db": "DB", "tts": "TTS", "qos": "QoS", "ca": "CA", "pagerduty": "PagerDuty",
	"ratelimiting": "Rate limiting", "websocket": "WebSocket",
}

// labelFor turns a JSON key into a label: "max_tool_chains" → "Max tool chains".
func labelFor(key string) string {
	words := strings.FieldsFunc(key, func(r rune) bool { return r == '_' || r == '-' })
	for i, w := range words {
		lw := strings.ToLower(w)
		if a, ok := acronyms[lw]; ok {
			words[i] = a
		} else if i == 0 {
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	if len(words) == 0 {
		return key
	}
	return strings.Join(words, " ")
}

func titleFor(key string) string { return labelFor(key) }

// enumFor returns the choices of a string field: its validate:"enum=a|b"
// tag, else the overlay.
func enumFor(sf reflect.StructField, path []string) []string {
	for _, part := range strings.Split(sf.Tag.Get("validate"), ",") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(part), "enum="); ok {
			return strings.Split(v, "|")
		}
	}
	return overlayEnum(path)
}

// docFor is the source comment of owner's field.
func docFor(owner reflect.Type, field string) string {
	pkg := owner.PkgPath()
	if i := strings.LastIndex(pkg, "/"); i >= 0 {
		pkg = pkg[i+1:]
	}
	return fieldDocs[pkg+"."+owner.Name()+"."+field]
}

// providerNames lists ai.providers[].name, the choices of the keys that
// name a provider.
func providerNames(effective map[string]interface{}) []string {
	ai, _ := effective["ai"].(map[string]interface{})
	list, _ := ai["providers"].([]interface{})
	var out []string
	for _, p := range list {
		if m, ok := p.(map[string]interface{}); ok {
			if n, _ := m["name"].(string); n != "" {
				out = append(out, n)
			}
		}
	}
	return out
}

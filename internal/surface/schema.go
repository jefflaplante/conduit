// Package surface implements the declarative scene graph that agents use to
// draw on a rich client (canvas + pinned widgets).
//
// The agent never sends code. It sends typed nodes ("gauge", "chart",
// "status_list", ...) that are validated here and rendered natively by the
// client. Everything in this package is standard-library only so it can be
// tested without the rest of the gateway.
package surface

import (
	"fmt"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

// Limits bound what one scene may contain. They protect the client renderer
// and the WebSocket frame budget from an over-eager model.
type Limits struct {
	MaxNodes       int // nodes per tree
	MaxDepth       int // nesting depth per tree
	MaxStringLen   int // characters per string property
	MaxTextLen     int // characters per long-text property (text.value, markdown.value)
	MaxHTMLLen     int // characters of markup in one html node
	MaxItems       int // entries per object/string array (rows, items, events)
	MaxNumbers     int // entries per numeric series
	MaxWidgets     int // pinned widgets per session
	MaxEncodedSize int // bytes of JSON per op
}

// DefaultLimits returns the limits used when config leaves them unset.
func DefaultLimits() Limits {
	return Limits{
		MaxNodes:       400,
		MaxDepth:       10,
		MaxStringLen:   2000,
		MaxTextLen:     20000,
		MaxHTMLLen:     100000,
		MaxItems:       500,
		MaxNumbers:     2000,
		MaxWidgets:     24,
		MaxEncodedSize: 256 * 1024,
	}
}

// WeatherIcons are the names an icon can have: weather conditions, day
// and night where they differ, plus a few readings that sit beside them.
// The client owns the artwork; an unknown name never reaches it.
var WeatherIcons = []string{
	"clear-day", "clear-night",
	"partly-cloudy-day", "partly-cloudy-night",
	"cloudy", "fog", "haze", "smoke",
	"drizzle", "rain", "heavy-rain", "showers-day", "showers-night",
	"thunderstorm", "snow", "sleet", "hail",
	"wind", "tornado", "hurricane",
	"hot", "cold", "sunrise", "sunset",
	"humidity", "umbrella", "rainbow", "moon",
}

// Node is one scene-graph node as decoded from JSON.
type Node = map[string]interface{}

type propKind int

const (
	kindString propKind = iota
	kindText            // a string allowed to be long (prose)
	kindHTML            // markup for the client's sandboxed web view
	kindNumber
	kindBool
	kindEnum
	kindNumbers
	kindStrings
	kindObjects
	kindRows
	kindID
	kindLink   // an http or https address the client opens in the user's browser
	kindMQTT   // an action's fixed MQTT publish (action_mqtt.go)
	kindEntity // a home entity id (entity_node.go)
)

type propSpec struct {
	kind     propKind
	required bool
	enum     []string
	item     map[string]propSpec // for kindObjects
	min, max float64             // for kindNumber when hasRange
	hasRange bool
}

type nodeSpec struct {
	props     map[string]propSpec
	container bool
}

// Tones are the semantic colors a node may ask for. The client maps them to
// its palette; agents never pick raw colors.
var Tones = []string{"neutral", "accent", "ok", "warn", "crit", "info", "muted"}

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.\-]{0,63}$`)

// ValidID reports whether s is usable as a node, widget or action id.
func ValidID(s string) bool { return idPattern.MatchString(s) }

func str(required bool) propSpec      { return propSpec{kind: kindString, required: required} }
func longText(required bool) propSpec { return propSpec{kind: kindText, required: required} }
func markup(required bool) propSpec   { return propSpec{kind: kindHTML, required: required} }
func link(required bool) propSpec     { return propSpec{kind: kindLink, required: required} }
func boolean() propSpec               { return propSpec{kind: kindBool} }
func num(required bool) propSpec      { return propSpec{kind: kindNumber, required: required} }
func tone() propSpec                  { return propSpec{kind: kindEnum, enum: Tones} }
func enum(vals ...string) propSpec    { return propSpec{kind: kindEnum, enum: vals} }
func reqEnum(vals ...string) propSpec {
	return propSpec{kind: kindEnum, enum: vals, required: true}
}
func rng(required bool, lo, hi float64) propSpec {
	return propSpec{kind: kindNumber, required: required, min: lo, max: hi, hasRange: true}
}
func objects(required bool, item map[string]propSpec) propSpec {
	return propSpec{kind: kindObjects, required: required, item: item}
}

// specs is the single source of truth for node types. SchemaDoc and the
// validator are both derived from it, so the tool description cannot drift
// from what is accepted.
var specs = map[string]nodeSpec{
	// Layout
	"stack": {container: true, props: map[string]propSpec{
		"axis":  enum("v", "h", "z"),
		"gap":   rng(false, 0, 64),
		"align": enum("start", "center", "end", "stretch"),
		"pad":   rng(false, 0, 64),
	}},
	"grid": {container: true, props: map[string]propSpec{
		"columns":  rng(false, 1, 12),
		"min_cell": rng(false, 40, 800),
		"gap":      rng(false, 0, 64),
	}},
	"panel": {container: true, props: map[string]propSpec{
		"title":    str(false),
		"subtitle": str(false),
	}},
	// A template is a layout the client already knows, filled by children
	// that name a "slot". It is optional: see template.go.
	"template": {container: true, props: map[string]propSpec{
		"name": {kind: kindID, required: true},
	}},
	"spacer":  {props: map[string]propSpec{"size": rng(false, 0, 256)}},
	"divider": {props: map[string]propSpec{}},

	// Content
	"text": {props: map[string]propSpec{
		"value":  longText(true),
		"style":  enum("display", "title", "body", "caption", "mono", "label"),
		"size":   enum("xs", "s", "m", "l", "xl"),
		"weight": enum("regular", "medium", "bold"),
		"italic": boolean(),
		"align":  enum("start", "center", "end"),
	}},
	// Markdown is prose with structure: the client renders headings,
	// lists, quotes, code, tables and inline emphasis in its own style.
	"markdown": {props: map[string]propSpec{
		"value": longText(true),
	}},
	// HTML and CSS, drawn by the client in a locked-down web view (see
	// doc.go and docs/rich-client.md). Nothing is fetched from the network.
	// `scripts` lets the page's own inline scripts run; `images` are
	// pictures the gateway stores (like an image node) and the markup
	// shows with <img src="media:NAME">. The gateway bounds the size and
	// does not rewrite the markup; containment is the client's job.
	"html": {props: map[string]propSpec{
		"value":   markup(true),
		"scripts": boolean(),
		"images": objects(false, map[string]propSpec{
			"name":       str(true),
			"path":       str(false),
			"url":        str(false),
			"media":      str(false),
			"media_type": str(false),
			"w":          num(false),
			"h":          num(false),
		}),
	}},
	// A picture: a file in the workspace (path) or on the web (url). The
	// gateway stores it and fills in media, media_type, w and h; the
	// client fetches the bytes from the gateway (image.go).
	"image": {props: map[string]propSpec{
		"path":       str(false),
		"url":        str(false),
		"alt":        str(false),
		"caption":    str(false),
		"fit":        enum("contain", "cover"),
		"media":      str(false),
		"media_type": str(false),
		"w":          num(false),
		"h":          num(false),
	}},
	// A line that opens a web page: a headline, a reference, "read more".
	"link": {props: map[string]propSpec{
		"label":  str(true),
		"href":   link(true),
		"detail": str(false), // a second, quieter line: the source, a date
	}},
	"metric": {props: map[string]propSpec{
		"label": str(true),
		"value": str(true),
		"unit":  str(false),
		"delta": str(false),
		"trend": enum("up", "down", "flat"),
		"icon":  enum(WeatherIcons...), // drawn beside the value
		"size":  enum("s", "m"),        // s: a compact reading, for a grid of several
	}},
	// The days (or hours) ahead, side by side: a label, a symbol, the
	// high and low, and one more line. The client lays them out in equal
	// columns and wraps them when the tile is narrow.
	"forecast": {props: map[string]propSpec{
		"days": objects(true, map[string]propSpec{
			"label":  str(true),
			"icon":   enum(WeatherIcons...),
			"high":   str(false),
			"low":    str(false),
			"detail": str(false),
		}),
	}},
	// A symbol the client draws in its own style, chosen by name.
	"icon": {props: map[string]propSpec{
		"name":  reqEnum(WeatherIcons...),
		"size":  enum("s", "m", "l", "xl"),
		"label": str(false), // what it means, for a caption and for assistive technology
	}},
	"gauge": {props: map[string]propSpec{
		"label": str(false),
		"value": num(true),
		"min":   num(false),
		"max":   num(false),
		"unit":  str(false),
		"style": enum("arc", "ring", "bar"),
	}},
	"progress": {props: map[string]propSpec{
		"label": str(false),
		"value": rng(true, 0, 1),
	}},
	"spark": {props: map[string]propSpec{
		"label":  str(false),
		"values": {kind: kindNumbers, required: true},
	}},
	"chart": {props: map[string]propSpec{
		"kind":     enum("line", "area", "bar"),
		"title":    str(false),
		"x_labels": {kind: kindStrings},
		"series": objects(true, map[string]propSpec{
			"name":   str(false),
			"values": {kind: kindNumbers, required: true},
			"tone":   tone(),
		}),
	}},
	"status_list": {props: map[string]propSpec{
		"items": objects(true, map[string]propSpec{
			"label":  str(true),
			"state":  reqEnum("ok", "warn", "crit", "unknown", "busy"),
			"detail": str(false),
			"href":   link(false),
		}),
	}},
	// A to-do list the user ticks off in the client. On a home tile a
	// tick is applied by the gateway at once, without an agent turn
	// (Hub.CheckHome); elsewhere the list is shown as it is.
	"checklist": {props: map[string]propSpec{
		"items": objects(true, map[string]propSpec{
			"id":     {kind: kindID, required: true},
			"label":  str(true),
			"done":   boolean(),
			"detail": str(false),
			"href":   link(false),
		}),
	}},
	"timeline": {props: map[string]propSpec{
		"events": objects(true, map[string]propSpec{
			"time":   str(false),
			"label":  str(true),
			"detail": str(false),
			"tone":   tone(),
			"href":   link(false),
		}),
	}},
	"log": {props: map[string]propSpec{
		"lines": objects(true, map[string]propSpec{
			"ts":    str(false),
			"level": enum("debug", "info", "warn", "error"),
			"text":  str(true),
		}),
	}},
	"table": {props: map[string]propSpec{
		"columns": {kind: kindStrings, required: true},
		"rows":    {kind: kindRows, required: true},
		// One address per row ("" for a row without one).
		"row_links": {kind: kindStrings},
	}},
	"kv": {props: map[string]propSpec{
		"pairs": objects(true, map[string]propSpec{
			"k":    str(true),
			"v":    str(true),
			"tone": tone(),
			"href": link(false),
			"icon": enum(WeatherIcons...),
		}),
	}},
	"graph": {props: map[string]propSpec{
		"nodes": objects(true, map[string]propSpec{
			"id":    {kind: kindID, required: true},
			"label": str(false),
			"group": str(false),
			"tone":  tone(),
		}),
		"edges": objects(false, map[string]propSpec{
			"from":  {kind: kindID, required: true},
			"to":    {kind: kindID, required: true},
			"label": str(false),
			"tone":  tone(),
		}),
	}},
	"path": {props: map[string]propSpec{
		"width":  rng(true, 1, 4096),
		"height": rng(true, 1, 4096),
		"shapes": objects(true, map[string]propSpec{
			"d":          str(true),
			"stroke":     tone(),
			"fill":       tone(),
			"line_width": rng(false, 0, 32),
			"opacity":    rng(false, 0, 1),
		}),
	}},

	// Interaction
	"action": {props: map[string]propSpec{
		"action_id": {kind: kindID, required: true},
		"label":     str(true),
		"confirm":   str(false),
		"mqtt":      {kind: kindMQTT},
	}},
	// A home device's state and controls (entity_node.go).
	"entity": entityNodeSpec,
}

// linkProp is accepted on every node, like "id" and "tone": the whole node
// opens that web page when the user activates it.
var linkProp = link(false)

// ValidLink reports whether s is an address a client may open: absolute
// http or https with a host, and no control characters or spaces.
func ValidLink(s string) bool {
	if s == "" || len(s) > 2000 || strings.ContainsAny(s, " \t\r\n\"<>") {
		return false
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}

// layoutProps are accepted on every node, like "id" and "tone". They are
// how the agent sizes and places a node inside its parent, so the layout is
// the agent's to describe. A node type's own property of the same name
// (path.width, path.height) takes precedence.
var layoutProps = map[string]propSpec{
	"span":   rng(false, 1, 12),                      // grid columns this node covers
	"grow":   rng(false, 0, 10),                      // share of spare room along the parent stack's axis
	"width":  rng(false, 8, 4096),                    // fixed width in points
	"height": rng(false, 8, 4096),                    // fixed height in points
	"place":  enum("start", "center", "end", "fill"), // position inside the node's cell
	"slot":   {kind: kindID},                         // which slot of the parent template this node fills
}

// NodeTypes returns the accepted node type names, built in and
// client-declared, sorted.
func NodeTypes() []string {
	out := make([]string, 0, len(specs))
	for name := range specs {
		out = append(out, name)
	}
	out = append(out, ClientNodeTypes()...)
	sort.Strings(out)
	return out
}

// ValidationError explains why a scene was rejected, with a JSON-ish path so
// the model can repair its own output.
type ValidationError struct {
	Path string
	Msg  string
}

func (e *ValidationError) Error() string { return e.Path + ": " + e.Msg }

func verr(path, format string, args ...interface{}) *ValidationError {
	return &ValidationError{Path: path, Msg: fmt.Sprintf(format, args...)}
}

// Stats summarizes a validated tree.
type Stats struct {
	Nodes   int
	Depth   int
	Actions []string // action ids present, sorted, deduplicated
}

type validator struct {
	lim     Limits
	nodes   int
	depth   int
	ids     map[string]struct{}
	actions map[string]struct{}
}

// Validate checks one node tree against the schema and limits.
func Validate(root Node, lim Limits) (*Stats, error) {
	if root == nil {
		return nil, verr("root", "is required")
	}
	v := &validator{lim: lim, ids: map[string]struct{}{}, actions: map[string]struct{}{}}
	if err := v.node(root, "root", 1); err != nil {
		return nil, err
	}
	st := &Stats{Nodes: v.nodes, Depth: v.depth}
	for a := range v.actions {
		st.Actions = append(st.Actions, a)
	}
	sort.Strings(st.Actions)
	return st, nil
}

func (v *validator) node(n Node, path string, depth int) error {
	if depth > v.lim.MaxDepth {
		return verr(path, "nesting deeper than %d levels", v.lim.MaxDepth)
	}
	if depth > v.depth {
		v.depth = depth
	}
	v.nodes++
	if v.nodes > v.lim.MaxNodes {
		return verr(path, "scene has more than %d nodes", v.lim.MaxNodes)
	}

	typ, ok := n["type"].(string)
	if !ok || typ == "" {
		return verr(path, `missing string "type" (one of: %s)`, strings.Join(NodeTypes(), ", "))
	}
	spec, ok := specFor(typ)
	if !ok {
		return verr(path+".type", "unknown node type %q (one of: %s)", typ, strings.Join(NodeTypes(), ", "))
	}

	for key, val := range n {
		switch key {
		case "type":
			continue
		case "id":
			id, ok := val.(string)
			if !ok || !ValidID(id) {
				return verr(path+".id", "must match [A-Za-z0-9][A-Za-z0-9_.-]{0,63}")
			}
			if _, dup := v.ids[id]; dup {
				return verr(path+".id", "duplicate node id %q", id)
			}
			v.ids[id] = struct{}{}
			continue
		case "tone":
			if err := v.prop(tone(), val, path+".tone"); err != nil {
				return err
			}
			continue
		case "href":
			if _, own := spec.props["href"]; !own {
				if err := v.prop(linkProp, val, path+".href"); err != nil {
					return err
				}
				continue
			}
		case "children":
			if !spec.container {
				return verr(path+".children", "%q cannot have children", typ)
			}
			kids, ok := val.([]interface{})
			if !ok {
				return verr(path+".children", "must be an array of nodes")
			}
			for i, k := range kids {
				child, ok := k.(map[string]interface{})
				if !ok {
					return verr(fmt.Sprintf("%s.children[%d]", path, i), "must be a node object")
				}
				if err := v.node(child, fmt.Sprintf("%s.children[%d]", path, i), depth+1); err != nil {
					return err
				}
			}
			continue
		}
		ps, known := spec.props[key]
		if !known {
			ps, known = layoutProps[key]
		}
		if !known {
			return verr(path+"."+key, "unknown property for %q (allowed: %s)", typ, allowedProps(spec))
		}
		if err := v.prop(ps, val, path+"."+key); err != nil {
			return err
		}
	}

	for key, ps := range spec.props {
		if ps.required {
			if _, present := n[key]; !present {
				return verr(path+"."+key, "is required for %q", typ)
			}
		}
	}
	if typ == "action" {
		if id, _ := n["action_id"].(string); id != "" {
			v.actions[id] = struct{}{}
		}
	}
	if typ == "table" {
		cols, _ := n["columns"].([]interface{})
		rows, _ := n["rows"].([]interface{})
		for i, r := range rows {
			if cells, _ := r.([]interface{}); len(cells) != len(cols) {
				return verr(fmt.Sprintf("%s.rows[%d]", path, i), "has %d cells, expected %d (one per column)", len(cells), len(cols))
			}
		}
		if links, ok := n["row_links"].([]interface{}); ok {
			if len(links) != len(rows) {
				return verr(path+".row_links", "has %d entries, expected %d (one per row, \"\" for none)", len(links), len(rows))
			}
			for i, l := range links {
				if s, _ := l.(string); s != "" && !ValidLink(s) {
					return verr(fmt.Sprintf("%s.row_links[%d]", path, i), "must be a full http:// or https:// address, or \"\"")
				}
			}
		}
	}
	return nil
}

func allowedProps(spec nodeSpec) string {
	names := []string{"id", "tone", "href"}
	if spec.container {
		names = append(names, "children")
	}
	for k := range spec.props {
		names = append(names, k)
	}
	for k := range layoutProps {
		if _, own := spec.props[k]; !own {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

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

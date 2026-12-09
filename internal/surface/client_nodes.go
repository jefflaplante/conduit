package surface

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Client-declared node types.
//
// The built-in node types (specs) are compiled into the gateway. A rich
// client can add presentational node types of its own in client_hello, so a
// new way of showing data needs a client release only: the client says what
// the node is called, what it is for and which properties it takes, and the
// gateway validates scenes against that and tells the agent about it
// through the same index and describe action as the built-in nodes.
//
// What a client can declare is deliberately narrow. A declared node is a
// leaf whose properties are plain data (strings, numbers, booleans, enums
// and lists of those). Anything with behaviour or a safety check stays
// built in: links, html, images, actions, checklists and containers. A
// declared node cannot replace a built-in one.
//
// Declarations are kept per client name and saved to a file, so a scheduled
// turn that runs with no client connected still knows the nodes, and a
// saved scene that uses one still validates after a restart.

// ClientProp is one property of a client-declared node.
type ClientProp struct {
	Name     string   `json:"name"`
	Kind     string   `json:"kind"` // string, text, number, bool, enum, strings, numbers, objects
	Required bool     `json:"required,omitempty"`
	Values   []string `json:"values,omitempty"` // enum
	Min      *float64 `json:"min,omitempty"`    // number
	Max      *float64 `json:"max,omitempty"`    // number
	// Item is the fields of each entry of an `objects` list. Fields are
	// string, text, number, bool or enum; lists do not nest.
	Item []ClientProp `json:"item,omitempty"`
}

// ClientNode is one node type a client declares.
type ClientNode struct {
	Type    string       `json:"type"`
	Summary string       `json:"summary"`         // one line for the index
	Notes   string       `json:"notes,omitempty"` // how to use it, for describe
	Props   []ClientProp `json:"props,omitempty"`
}

// Bounds on what one client may declare. The text reaches the model, so it
// is kept short.
const (
	maxClientNodes      = 48
	maxClientProps      = 24
	maxClientItemProps  = 12
	maxClientEnumValues = 64
	maxClientSummary    = 100
	maxClientNotes      = 600
)

var (
	clientTypePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{1,31}$`)
	clientPropPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	clientEnumPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.\-]{0,39}$`)
)

// reservedProps are the property names every node already has, plus
// "source": a live device binding (source_binding.go) belongs to the
// built-in metric, gauge and spark only, so no client-declared node may
// carry a property of that name.
func reservedProp(name string) bool {
	switch name {
	case "type", "id", "tone", "href", "children", "source":
		return true
	}
	_, layout := layoutProps[name]
	return layout
}

type clientNodeInfo struct {
	spec    nodeSpec
	summary string
	notes   string
	clients []string // names of the clients that declare it, sorted
}

// clientNodes is process-wide, like specs: Validate and the schema text are
// package functions. nodes is the lookup table, guarded by the registry's
// lock and rebuilt whenever the declarations change.
var clientNodes = struct {
	declRegistry[ClientNode]
	nodes map[string]clientNodeInfo
}{nodes: map[string]clientNodeInfo{}}

// specFor returns the spec of a node type, built in or client-declared.
func specFor(typ string) (nodeSpec, bool) {
	if spec, ok := specs[typ]; ok {
		return spec, true
	}
	clientNodes.RLock()
	defer clientNodes.RUnlock()
	info, ok := clientNodes.nodes[typ]
	return info.spec, ok
}

func clientNodeFor(typ string) (clientNodeInfo, bool) {
	clientNodes.RLock()
	defer clientNodes.RUnlock()
	info, ok := clientNodes.nodes[typ]
	return info, ok
}

// ClientNodeTypes returns the client-declared node types, sorted.
func ClientNodeTypes() []string {
	clientNodes.RLock()
	defer clientNodes.RUnlock()
	out := make([]string, 0, len(clientNodes.nodes))
	for name := range clientNodes.nodes {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// ClientNodeLines returns "type: summary" for each node type declared by
// one of the named clients, sorted. The gateway puts them in the turn's
// Display note, because the tool description is fixed when the gateway
// starts and so only lists what was declared before then.
func ClientNodeLines(clients []string) []string {
	clientNodes.RLock()
	defer clientNodes.RUnlock()
	var out []string
	for name, info := range clientNodes.nodes {
		for _, c := range info.clients {
			if contains(clients, c) {
				out = append(out, name+": "+info.summary)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

func oneLine(s string, max int) string {
	return clip(strings.Join(strings.Fields(s), " "), max)
}

func clientPropSpec(p ClientProp, nested bool) (propSpec, error) {
	ps := propSpec{required: p.Required}
	switch p.Kind {
	case "string":
		ps.kind = kindString
	case "text":
		ps.kind = kindText
	case "bool":
		ps.kind = kindBool
	case "number":
		ps.kind = kindNumber
		if p.Min != nil && p.Max != nil {
			if *p.Min > *p.Max {
				return ps, fmt.Errorf("%s: min is above max", p.Name)
			}
			ps.min, ps.max, ps.hasRange = *p.Min, *p.Max, true
		}
	case "enum":
		if len(p.Values) == 0 || len(p.Values) > maxClientEnumValues {
			return ps, fmt.Errorf("%s: an enum needs 1 to %d values", p.Name, maxClientEnumValues)
		}
		for _, v := range p.Values {
			if !clientEnumPattern.MatchString(v) {
				return ps, fmt.Errorf("%s: enum value %q is not a short name", p.Name, clip(v, 40))
			}
		}
		ps.kind, ps.enum = kindEnum, append([]string(nil), p.Values...)
	case "strings", "numbers", "objects":
		if nested {
			return ps, fmt.Errorf("%s: lists do not nest", p.Name)
		}
		switch p.Kind {
		case "strings":
			ps.kind = kindStrings
		case "numbers":
			ps.kind = kindNumbers
		default:
			if len(p.Item) == 0 || len(p.Item) > maxClientItemProps {
				return ps, fmt.Errorf("%s: an objects list needs 1 to %d item fields", p.Name, maxClientItemProps)
			}
			ps.kind, ps.item = kindObjects, map[string]propSpec{}
			for _, ip := range p.Item {
				if !clientPropPattern.MatchString(ip.Name) {
					return ps, fmt.Errorf("%s: bad item field name %q", p.Name, clip(ip.Name, 40))
				}
				if _, dup := ps.item[ip.Name]; dup {
					return ps, fmt.Errorf("%s: duplicate item field %q", p.Name, ip.Name)
				}
				ips, err := clientPropSpec(ip, true)
				if err != nil {
					return ps, fmt.Errorf("%s.%v", p.Name, err)
				}
				ps.item[ip.Name] = ips
			}
		}
	default:
		return ps, fmt.Errorf("%s: kind %q is not one a client can declare", p.Name, clip(p.Kind, 20))
	}
	return ps, nil
}

// clientNodeSpec checks one declaration and builds its spec.
func clientNodeSpec(n ClientNode) (nodeSpec, error) {
	spec := nodeSpec{props: map[string]propSpec{}}
	if !clientTypePattern.MatchString(n.Type) {
		return spec, fmt.Errorf("type must match [a-z][a-z0-9_]{1,31}")
	}
	if _, builtin := specs[n.Type]; builtin {
		return spec, fmt.Errorf("%q is a built-in node type", n.Type)
	}
	if strings.TrimSpace(n.Summary) == "" {
		return spec, fmt.Errorf("summary is required")
	}
	if len(n.Props) > maxClientProps {
		return spec, fmt.Errorf("more than %d properties", maxClientProps)
	}
	for _, p := range n.Props {
		if !clientPropPattern.MatchString(p.Name) || reservedProp(p.Name) {
			return spec, fmt.Errorf("property name %q is invalid or reserved", clip(p.Name, 40))
		}
		if _, dup := spec.props[p.Name]; dup {
			return spec, fmt.Errorf("duplicate property %q", p.Name)
		}
		ps, err := clientPropSpec(p, false)
		if err != nil {
			return spec, err
		}
		spec.props[p.Name] = ps
	}
	return spec, nil
}

// DeclareClientNodes replaces the node types client declares with nodes.
// A declaration that is not usable is left out and reported in rejected
// ("type: reason"); the rest are accepted. An empty list withdraws what
// the client declared before. changed reports whether the vocabulary the
// agent sees is different afterwards.
func DeclareClientNodes(client string, nodes []ClientNode) (accepted, rejected []string, changed bool) {
	if !ValidID(client) {
		return nil, []string{"client name is not a valid id"}, false
	}
	var clean []ClientNode
	seen := map[string]bool{}
	for _, n := range nodes {
		name := clip(n.Type, 40)
		switch {
		case len(clean) >= maxClientNodes:
			rejected = append(rejected, name+": more than "+fmt.Sprint(maxClientNodes)+" node types")
			continue
		case seen[n.Type]:
			rejected = append(rejected, name+": declared twice")
			continue
		}
		if _, err := clientNodeSpec(n); err != nil {
			rejected = append(rejected, name+": "+err.Error())
			continue
		}
		seen[n.Type] = true
		n.Summary = oneLine(n.Summary, maxClientSummary)
		n.Notes = oneLine(n.Notes, maxClientNotes)
		clean = append(clean, n)
		accepted = append(accepted, n.Type)
	}

	changed, err := clientNodes.declare(client, clean, rebuildClientNodesLocked)
	if err != nil {
		return nil, append(rejected, err.Error()), false
	}
	return accepted, rejected, changed
}

// rebuildClientNodesLocked derives the lookup table. When two clients
// declare the same type, the one that declared most recently defines it.
func rebuildClientNodesLocked() {
	nodes := map[string]clientNodeInfo{}
	for _, client := range clientNodes.order {
		for _, n := range clientNodes.byClient[client] {
			spec, err := clientNodeSpec(n)
			if err != nil {
				continue
			}
			info := clientNodeInfo{spec: spec, summary: n.Summary, notes: n.Notes, clients: nodes[n.Type].clients}
			info.clients = append(append([]string(nil), info.clients...), client)
			sort.Strings(info.clients)
			nodes[n.Type] = info
		}
	}
	clientNodes.nodes = nodes
}

// UnusableClientNode is a saved declaration that no longer passes the
// checks (a property name that became reserved, such as "source", or any
// other rule), so it is left out. Client and Type are safe to log: the
// client name is a valid id and the type keeps only [A-Za-z0-9_.-], at
// most 40 characters.
type UnusableClientNode struct {
	Client, Type, Reason string
}

// UnusableClientNodes lists the saved declarations that are kept in the
// file but left out of the vocabulary, sorted, so the gateway can say so
// after UseClientNodeFile instead of dropping them silently.
func UnusableClientNodes() []UnusableClientNode {
	clientNodes.RLock()
	defer clientNodes.RUnlock()
	var out []UnusableClientNode
	for _, client := range clientNodes.order {
		for _, n := range clientNodes.byClient[client] {
			if _, err := clientNodeSpec(n); err != nil {
				out = append(out, UnusableClientNode{Client: client, Type: safeName(n.Type), Reason: oneLine(err.Error(), 120)})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Client != out[j].Client {
			return out[i].Client < out[j].Client
		}
		return out[i].Type < out[j].Type
	})
	return out
}

// safeName keeps the characters of an id ([A-Za-z0-9_.-]) and replaces any
// other with '?', clipped to 40, for a log line.
func safeName(s string) string {
	r := []rune(clip(s, 40))
	for i, c := range r {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == '-') {
			r[i] = '?'
		}
	}
	return string(r)
}

// UseClientNodeFile makes path the place client declarations are saved and
// loads what it holds. Call it before any saved scene is loaded: a scene
// that uses a client-declared node only validates once the node is known.
// A missing file is not an error. Every entry is checked again on load.
func UseClientNodeFile(path string) error {
	return clientNodes.use(path, "node", maxClientNodes, rebuildClientNodesLocked)
}

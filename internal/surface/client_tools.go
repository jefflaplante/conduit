package surface

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// Client-declared tools.
//
// A rich client is also something the agent can act through: show a
// notification, speak, open a page. Like node types (client_nodes.go), the
// client says what it offers in client_hello, so a new ability needs a
// client release only. The gateway keeps the declarations, tells the agent
// about them through the Device tool, checks a call's arguments against
// the declaration and passes the call to a connected client (client_call.go).
//
// The gateway does not know what a tool does. It is the client that acts,
// on the user's own device, and only owner connections may declare tools,
// because the descriptions reach the model.
//
// Declarations are kept per client name and saved, so the agent knows a
// tool exists while no client is connected; a call then fails cleanly and
// the agent can reach the user another way.

// ClientTool is one tool a client declares.
type ClientTool struct {
	Name    string `json:"name"`
	Summary string `json:"summary"`         // one line for the index
	Notes   string `json:"notes,omitempty"` // how to use it, for describe
	// Deliver says where a call goes when several connected clients offer
	// the tool: "one" (the default: a client showing the calling session if
	// there is one, else any) or "all" (every one of them, as for a
	// notification).
	Deliver string       `json:"deliver,omitempty"`
	Params  []ClientProp `json:"params,omitempty"`
}

const maxClientTools = 32

var clientToolPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{1,31}$`)

type clientToolInfo struct {
	params  map[string]propSpec
	summary string
	notes   string
	all     bool
	clients []string // names of the clients that declare it, sorted
}

var clientTools = struct {
	sync.RWMutex
	byClient map[string][]ClientTool
	order    []string // client names, least recently declared first
	tools    map[string]clientToolInfo
	path     string
}{byClient: map[string][]ClientTool{}, tools: map[string]clientToolInfo{}}

func clientToolSpec(t ClientTool) (map[string]propSpec, error) {
	params := map[string]propSpec{}
	if !clientToolPattern.MatchString(t.Name) {
		return nil, fmt.Errorf("name must match [a-z][a-z0-9_]{1,31}")
	}
	if strings.TrimSpace(t.Summary) == "" {
		return nil, fmt.Errorf("summary is required")
	}
	if t.Deliver != "" && t.Deliver != "one" && t.Deliver != "all" {
		return nil, fmt.Errorf("deliver must be one or all")
	}
	if len(t.Params) > maxClientProps {
		return nil, fmt.Errorf("more than %d parameters", maxClientProps)
	}
	for _, p := range t.Params {
		if !clientPropPattern.MatchString(p.Name) {
			return nil, fmt.Errorf("parameter name %q is invalid", clip(p.Name, 40))
		}
		if _, dup := params[p.Name]; dup {
			return nil, fmt.Errorf("duplicate parameter %q", p.Name)
		}
		ps, err := clientPropSpec(p, false)
		if err != nil {
			return nil, err
		}
		params[p.Name] = ps
	}
	return params, nil
}

// DeclareClientTools replaces the tools client declares with tools. An
// unusable declaration is left out and reported in rejected ("name:
// reason"). An empty list withdraws what the client declared before.
// changed reports whether what the agent is told is different afterwards.
func DeclareClientTools(client string, tools []ClientTool) (accepted, rejected []string, changed bool) {
	if !ValidID(client) {
		return nil, []string{"client name is not a valid id"}, false
	}
	var clean []ClientTool
	seen := map[string]bool{}
	for _, t := range tools {
		name := clip(t.Name, 40)
		switch {
		case len(clean) >= maxClientTools:
			rejected = append(rejected, name+": more than "+fmt.Sprint(maxClientTools)+" tools")
			continue
		case seen[t.Name]:
			rejected = append(rejected, name+": declared twice")
			continue
		}
		if _, err := clientToolSpec(t); err != nil {
			rejected = append(rejected, name+": "+err.Error())
			continue
		}
		seen[t.Name] = true
		t.Summary = oneLine(t.Summary, maxClientSummary)
		t.Notes = oneLine(t.Notes, maxClientNotes)
		clean = append(clean, t)
		accepted = append(accepted, t.Name)
	}

	clientTools.Lock()
	defer clientTools.Unlock()
	before, _ := json.Marshal(clientTools.byClient[client])
	after, _ := json.Marshal(clean)
	if string(before) == string(after) {
		return accepted, rejected, false
	}
	order := clientTools.order[:0:0]
	for _, name := range clientTools.order {
		if name != client {
			order = append(order, name)
		}
	}
	if len(clean) == 0 {
		delete(clientTools.byClient, client)
	} else {
		clientTools.byClient[client] = clean
		order = append(order, client)
		for len(order) > maxDeclaringClients {
			delete(clientTools.byClient, order[0])
			order = order[1:]
		}
	}
	clientTools.order = order
	rebuildClientToolsLocked()
	saveClientToolsLocked()
	return accepted, rejected, true
}

// rebuildClientToolsLocked derives the lookup table. When two clients
// declare the same tool, the one that declared most recently defines it.
func rebuildClientToolsLocked() {
	tools := map[string]clientToolInfo{}
	for _, client := range clientTools.order {
		for _, t := range clientTools.byClient[client] {
			params, err := clientToolSpec(t)
			if err != nil {
				continue
			}
			info := clientToolInfo{params: params, summary: t.Summary, notes: t.Notes, all: t.Deliver == "all"}
			info.clients = append(append([]string(nil), tools[t.Name].clients...), client)
			sort.Strings(info.clients)
			tools[t.Name] = info
		}
	}
	clientTools.tools = tools
}

type clientToolFile struct {
	Order   []string                `json:"order"`
	Clients map[string][]ClientTool `json:"clients"`
}

func saveClientToolsLocked() {
	if clientTools.path == "" {
		return
	}
	raw, err := json.MarshalIndent(clientToolFile{Order: clientTools.order, Clients: clientTools.byClient}, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(clientTools.path), 0o700); err != nil {
		return
	}
	tmp := clientTools.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, clientTools.path)
}

// UseClientToolFile makes path the place tool declarations are saved and
// loads what it holds. A missing file is not an error. Every entry is
// checked again on load.
func UseClientToolFile(path string) error {
	clientTools.Lock()
	defer clientTools.Unlock()
	clientTools.path = path
	clientTools.byClient = map[string][]ClientTool{}
	clientTools.order = nil
	defer rebuildClientToolsLocked()
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("surface: could not read client tool declarations: %w", err)
	}
	var file clientToolFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return fmt.Errorf("surface: client tool declarations are not valid JSON: %w", err)
	}
	for _, client := range file.Order {
		tools := file.Clients[client]
		if !ValidID(client) || len(tools) == 0 || len(clientTools.order) >= maxDeclaringClients {
			continue
		}
		if _, dup := clientTools.byClient[client]; dup {
			continue
		}
		if len(tools) > maxClientTools {
			tools = tools[:maxClientTools]
		}
		clientTools.byClient[client] = tools
		clientTools.order = append(clientTools.order, client)
	}
	return nil
}

// ClientToolNames returns the declared tool names, sorted.
func ClientToolNames() []string {
	clientTools.RLock()
	defer clientTools.RUnlock()
	out := make([]string, 0, len(clientTools.tools))
	for name := range clientTools.tools {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func clientToolFor(name string) (clientToolInfo, bool) {
	clientTools.RLock()
	defer clientTools.RUnlock()
	info, ok := clientTools.tools[name]
	return info, ok
}

// ClientToolIndex is one line per declared tool, for the Device tool's
// description and its list action. Empty when nothing is declared.
func ClientToolIndex() string {
	var b strings.Builder
	for _, name := range ClientToolNames() {
		info, _ := clientToolFor(name)
		b.WriteString("- ")
		b.WriteString(name)
		b.WriteString(": ")
		b.WriteString(info.summary)
		b.WriteString(" (")
		b.WriteString(strings.Join(info.clients, ", "))
		b.WriteString(")\n")
	}
	return b.String()
}

// DescribeClientTools returns the parameters and notes of the named tools
// (all of them when names is empty). Unknown names are listed with the
// known ones.
func DescribeClientTools(names []string) string {
	if len(names) == 0 {
		names = ClientToolNames()
	}
	if len(names) == 0 {
		return "No device has declared any tools.\n"
	}
	var b strings.Builder
	b.WriteString("A `*` marks a required parameter.\n")
	var unknown []string
	seen := map[string]bool{}
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		info, ok := clientToolFor(name)
		if !ok {
			unknown = append(unknown, name)
			continue
		}
		b.WriteString("- ")
		b.WriteString(name)
		if len(info.params) > 0 {
			b.WriteString(": ")
			b.WriteString(describeProps(info.params))
		}
		b.WriteString("\n  ")
		b.WriteString(strings.TrimSpace(info.summary + ". " + info.notes))
		b.WriteString(" Offered by " + strings.Join(info.clients, ", "))
		if info.all {
			b.WriteString("; a call goes to every connected one.\n")
		} else {
			b.WriteString("; a call goes to one connected one.\n")
		}
	}
	if len(unknown) > 0 {
		b.WriteString("Not device tools: " + strings.Join(unknown, ", ") + ". Device tools: " + strings.Join(ClientToolNames(), ", ") + ".\n")
	}
	return b.String()
}

// validateClientCall checks args against the tool's declaration.
func validateClientCall(tool string, args map[string]interface{}, lim Limits) (clientToolInfo, error) {
	info, ok := clientToolFor(tool)
	if !ok {
		return info, verr("tool", "%q is not a device tool (known: %s)", clip(tool, 40), strings.Join(ClientToolNames(), ", "))
	}
	v := &validator{lim: lim, ids: map[string]struct{}{}, actions: map[string]struct{}{}}
	for key, val := range args {
		ps, known := info.params[key]
		if !known {
			return info, verr("args."+key, "unknown parameter (allowed: %s)", keysOf(info.params))
		}
		if err := v.prop(ps, val, "args."+key); err != nil {
			return info, err
		}
	}
	for key, ps := range info.params {
		if ps.required {
			if _, present := args[key]; !present {
				return info, verr("args."+key, "is required")
			}
		}
	}
	return info, nil
}

package surface

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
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
	Deliver string `json:"deliver,omitempty"`
	// Queue: a call that cannot reach this client because it is not
	// connected is kept and sent when it next connects (client_queue.go).
	// For things still worth doing later, such as a notification.
	Queue  bool         `json:"queue,omitempty"`
	Params []ClientProp `json:"params,omitempty"`
}

const maxClientTools = 32

var clientToolPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{1,31}$`)

type clientToolInfo struct {
	params  map[string]propSpec
	summary string
	notes   string
	all     bool
	queue   bool
	clients []string // names of the clients that declare it, sorted
}

// clientTools holds the declarations and two lookup tables guarded by the
// registry's lock: what each client name declared (a call is checked
// against the declaration of the client it goes to), and one entry per
// tool name for telling the agent about it (the most recent declaration).
var clientTools = struct {
	declRegistry[ClientTool]
	tools     map[string]clientToolInfo
	perClient map[string]map[string]clientToolInfo
}{tools: map[string]clientToolInfo{}, perClient: map[string]map[string]clientToolInfo{}}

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

	changed, err := clientTools.declare(client, clean, rebuildClientToolsLocked)
	if err != nil {
		return nil, append(rejected, err.Error()), false
	}
	return accepted, rejected, changed
}

// rebuildClientToolsLocked derives the lookup tables. When two clients
// declare the same tool, the one that declared most recently is the one
// the agent is told about; each is still called by its own declaration.
func rebuildClientToolsLocked() {
	tools := map[string]clientToolInfo{}
	perClient := map[string]map[string]clientToolInfo{}
	for _, client := range clientTools.order {
		for _, t := range clientTools.byClient[client] {
			params, err := clientToolSpec(t)
			if err != nil {
				continue
			}
			info := clientToolInfo{params: params, summary: t.Summary, notes: t.Notes, all: t.Deliver == "all", queue: t.Queue}
			if perClient[client] == nil {
				perClient[client] = map[string]clientToolInfo{}
			}
			perClient[client][t.Name] = info
			info.clients = append(append([]string(nil), tools[t.Name].clients...), client)
			sort.Strings(info.clients)
			tools[t.Name] = info
		}
	}
	clientTools.tools = tools
	clientTools.perClient = perClient
}

// UseClientToolFile makes path the place tool declarations are saved and
// loads what it holds. A missing file is not an error. Every entry is
// checked again on load.
func UseClientToolFile(path string) error {
	return clientTools.use(path, "tool", maxClientTools, rebuildClientToolsLocked)
}

// clientToolSnapshot returns the per-tool table as it is at one moment.
// The table is replaced, never changed in place, so the map can be read
// after the lock is released.
func clientToolSnapshot() map[string]clientToolInfo {
	clientTools.RLock()
	defer clientTools.RUnlock()
	return clientTools.tools
}

func sortedToolNames(tools map[string]clientToolInfo) []string {
	out := make([]string, 0, len(tools))
	for name := range tools {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// ClientToolNames returns the declared tool names, sorted.
func ClientToolNames() []string {
	return sortedToolNames(clientToolSnapshot())
}

// clientToolFor is the declaration the agent is told about.
func clientToolFor(name string) (clientToolInfo, bool) {
	info, ok := clientToolSnapshot()[name]
	return info, ok
}

// clientToolOf is what one client name declared for the tool.
func clientToolOf(client, name string) (clientToolInfo, bool) {
	clientTools.RLock()
	defer clientTools.RUnlock()
	info, ok := clientTools.perClient[client][name]
	return info, ok
}

// clientsDeclaring returns what each client name declared for the tool.
func clientsDeclaring(name string) map[string]clientToolInfo {
	clientTools.RLock()
	defer clientTools.RUnlock()
	out := map[string]clientToolInfo{}
	for client, tools := range clientTools.perClient {
		if info, ok := tools[name]; ok {
			out[client] = info
		}
	}
	return out
}

// ClientToolIndex is one line per declared tool, for the Device tool's
// description and its list action. Empty when nothing is declared.
func ClientToolIndex() string {
	tools := clientToolSnapshot()
	var b strings.Builder
	for _, name := range sortedToolNames(tools) {
		info := tools[name]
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

// ClientToolLines returns "name: summary" for each tool declared by one of
// the named clients, sorted. The gateway puts them in the turn's Display
// note, because the Device tool's description is fixed when the gateway
// starts and so only lists what was declared before then.
func ClientToolLines(clients []string) []string {
	tools := clientToolSnapshot()
	var out []string
	for _, name := range sortedToolNames(tools) {
		for _, c := range tools[name].clients {
			if contains(clients, c) {
				out = append(out, name+": "+tools[name].summary)
				break
			}
		}
	}
	return out
}

// DescribeClientTools returns the parameters and notes of the named tools
// (all of them when names is empty). Unknown names are listed with the
// known ones.
func DescribeClientTools(names []string) string {
	tools := clientToolSnapshot()
	known := sortedToolNames(tools)
	if len(names) == 0 {
		names = known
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
		info, ok := tools[name]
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
			b.WriteString("; a call goes to every connected one.")
		} else {
			b.WriteString("; a call goes to one connected one.")
		}
		if info.queue {
			b.WriteString(" A device that is not connected gets it when it next connects; the result says `queued`, which means the user has not seen it yet.")
		}
		b.WriteString("\n")
	}
	if len(unknown) > 0 {
		b.WriteString("Not device tools: " + strings.Join(unknown, ", ") + ". Device tools: " + strings.Join(known, ", ") + ".\n")
	}
	return b.String()
}

// checkClientArgs checks args against one declaration of a tool.
func checkClientArgs(info clientToolInfo, args map[string]interface{}, lim Limits) error {
	v := &validator{lim: lim, ids: map[string]struct{}{}, actions: map[string]struct{}{}}
	for key, val := range args {
		ps, known := info.params[key]
		if !known {
			return verr("args."+key, "unknown parameter (allowed: %s)", keysOf(info.params))
		}
		if err := v.prop(ps, val, "args."+key); err != nil {
			return err
		}
	}
	for key, ps := range info.params {
		if ps.required {
			if _, present := args[key]; !present {
				return verr("args."+key, "is required")
			}
		}
	}
	return nil
}

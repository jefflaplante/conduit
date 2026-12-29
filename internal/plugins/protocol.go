// Package plugins runs external programs that add tools to the agent
// (docs/plugins.md).
//
// A plugin is an executable named in the config's `plugins` section. The
// gateway runs it once per request, without a shell, with a small
// environment, a timeout and bounded output, and speaks protocol 1 with it:
//
//	<path> <args...> manifest       → Manifest on stdout
//	<path> <args...> call <tool>    → CallRequest on stdin, CallResult on stdout
//	<path> <args...> view <name>    → ViewRequest on stdin, ViewResult on stdout
//
// Load reads every manifest at start; each declared tool becomes a
// types.Tool named <plugin>_<tool>. A tool failure is a CallResult with
// ok false (exit status 0); a non-zero exit is a protocol failure, reported
// with the end of stderr.
package plugins

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"conduit/internal/config"
)

// ProtocolVersion is the plugin protocol the gateway speaks.
const ProtocolVersion = 1

// Bounds on what a plugin may declare and return.
const (
	MaxManifestBytes    = 256 << 10
	MaxResultBytes      = 1 << 20
	MaxStderrBytes      = 8 << 10
	MaxTools            = 64
	MaxViews            = 24
	MaxDescriptionChars = 1024
	MaxGuideChars       = 4000
	MaxSchemaBytes      = 16 << 10
	MaxErrorChars       = 2000
	// MaxNeeds is how many reads of other plugins one tool or view may
	// declare, MaxPeerBytes the most data one of them may return
	// (peers.go).
	MaxNeeds     = 4
	MaxPeerBytes = 256 << 10
)

// Bounds on an ingest call's answer (Plugin.CallIngest). The `data` goes
// back whole to the device that posted, so it gets the full megabyte to
// itself: the rest of the result document (ok, content, changed) has
// IngestEnvelopeBytes beside it instead of coming out of the same budget
// as it does for every other call.
const (
	MaxIngestDataBytes  = 1 << 20
	IngestEnvelopeBytes = 64 << 10
)

// Manifest is what `manifest` prints.
type Manifest struct {
	Protocol    int    `json:"protocol"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	Description string `json:"description"`
	Guide       string `json:"guide,omitempty"`
	Tools       []Tool `json:"tools"`
	Views       []View `json:"views,omitempty"`
	// SignIn names the tool that signs a person in to an outside service
	// from their own chat (signin.go). It must be a write tool whose only
	// origin is cli.
	SignIn string `json:"sign_in,omitempty"`
}

// Tool is one operation a plugin offers.
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
	// Effect is "read" or "write".
	Effect string `json:"effect"`
	// Changes names the views a successful call may change.
	Changes []string `json:"changes,omitempty"`
	// Origins lists the call origins the tool accepts; empty lets anyone
	// call. Plugin.Call refuses another origin before the plugin runs,
	// whoever is calling (agent, tap, timer, device, command line), and
	// the plugin checks again itself.
	Origins []string `json:"origins,omitempty"`
	// DataInMessage asks that the call's `data` be shown to the model
	// beside the text (PluginTool.IncludeDataInModelOutput), for tools
	// whose useful answer lives in the structured result.
	DataInMessage bool `json:"data_in_message,omitempty"`
	// Share offers a read tool to other plugins' needs (peers.go).
	Share bool `json:"share,omitempty"`
	// Needs is what the gateway reads from other plugins before it runs
	// the tool.
	Needs []Need `json:"needs,omitempty"`
}

// Need is one read of another plugin's shared tool, which the gateway
// makes before it runs the tool or draws the view that declares it. The
// protocol stays one-shot: a plugin never calls back.
type Need struct {
	// As names the answer in the request's peers.
	As     string `json:"as"`
	Plugin string `json:"plugin"`
	Tool   string `json:"tool"`
	// Args are the call's arguments. A string that is exactly
	// "{{args.<name>}}" takes the value of the caller's (the sheet's)
	// argument, and is left out when there is none.
	Args map[string]any `json:"args,omitempty"`
}

// Read is the need as the config entry's `reads` lists it.
func (n Need) Read() string { return n.Plugin + "." + n.Tool }

// The codes of a peer read that brought nothing back.
const (
	PeerNotAllowed = "not_allowed" // no consent, not shared, or the peer refused
	PeerNotFound   = "not_found"   // no such plugin is loaded, or it has no such tool
	PeerTimeout    = "timeout"
	PeerTooLarge   = "too_large"
	PeerFailed     = "failed"
)

// Peer is the answer to one need.
type Peer struct {
	OK   bool            `json:"ok"`
	Data json.RawMessage `json:"data,omitempty"`
	Code string          `json:"code,omitempty"`
}

// View is a scene a plugin can draw for rich clients.
type View struct {
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description"`
	// Sheet marks a view drawn with arguments when a row of one of the
	// plugin's tiles opens it (surface/list_sheet.go). It is never a tile.
	Sheet bool `json:"sheet,omitempty"`
	// Personal marks a view of one person's own records: household_views
	// never shares it.
	Personal bool `json:"personal,omitempty"`
	// Needs is what the gateway reads from other plugins before it draws
	// the view.
	Needs []Need `json:"needs,omitempty"`
}

// SheetCapability is what the gateway lists in ViewRequest.Supports: it
// opens sheets, so a view may give rows a `sheet` and an `input_text`.
const SheetCapability = "surface.sheet.v1"

// RichCapability is listed there too: the gateway accepts the scene
// additions of surface/rich_nodes.go in a view (row thumbnails and
// columns, buttons that open sheets, chips and the rest) and rewrites
// them for the clients that do not draw them.
const RichCapability = "surface.rich.v1"

// CompactCapability is listed there too: the gateway accepts the compact
// additions of surface/compact_nodes.go (links, small round buttons with a
// ring and a fill, small covers with a badge, rows that wrap, text cut to
// a few lines, smaller row thumbnails, a slider's width) and rewrites them
// for the clients that do not draw them.
const CompactCapability = "surface.compact.v1"

// BarsCapability is listed there too: the gateway accepts the bar additions
// of surface/bars_nodes.go (a list row's `bar`, a chart's `stacked` and
// `limit`) and leaves them out for the clients that do not draw them.
const BarsCapability = "surface.bars.v1"

// FormsCapability is listed there too: the gateway accepts the form
// additions of surface/action_form.go (a text field's `multiline` and
// `content`, a form's `submit`) and leaves them out for the clients that do
// not draw them.
const FormsCapability = "surface.forms.v1"

// ViewRequest is written to the plugin's stdin for `view`. A plugin
// written before it existed reads nothing and draws the view as it always
// did; one that reads it must also draw sensibly on an empty stdin, which
// is what an older gateway gives it.
type ViewRequest struct {
	Protocol int    `json:"protocol"`
	View     string `json:"view"`
	// Args are the opening row's arguments, for a sheet view.
	Args map[string]any `json:"args,omitempty"`
	// Supports names what the gateway can do with the scene beyond
	// protocol 1 as first written.
	Supports []string `json:"supports,omitempty"`
	// Peers are the answers to the view's needs, by their `as`.
	Peers map[string]Peer `json:"peers,omitempty"`
}

// CallRequest is written to the plugin's stdin for `call`.
type CallRequest struct {
	Protocol int            `json:"protocol"`
	Tool     string         `json:"tool"`
	Args     map[string]any `json:"args"`
	Context  CallContext    `json:"context"`
	// Peers are the answers to the tool's needs, by their `as`.
	Peers map[string]Peer `json:"peers,omitempty"`
}

// The origins of a call.
const (
	OriginAgent = "agent" // a model turn
	OriginTap   = "tap"   // a swipe on a row of the plugin's home tile
	OriginCLI   = "cli"   // conduit plugins call
	// OriginDevice is a body one of the owner's devices posted to
	// POST /api/plugins/<name>/ingest, .../query or .../call/<tool>.
	OriginDevice = "device"
	OriginTimer  = "timer" // the gateway's timer (config tick)
	// OriginPlugin is the gateway reading a shared tool for another
	// plugin's need (peers.go).
	OriginPlugin = "plugin"
)

// RootView is the root_origin of a read made to draw a tile or a sheet:
// the owner's own screen, which the agent does not see.
const RootView = "view"

// knownOrigin reports whether s is one of the origins above.
func knownOrigin(s string) bool {
	switch s {
	case OriginAgent, OriginTap, OriginCLI, OriginDevice, OriginTimer, OriginPlugin:
		return true
	}
	return false
}

// originAllowed reports whether origin may call a tool that lists
// origins; an empty list lets anyone call.
func originAllowed(origins []string, origin string) bool {
	if len(origins) == 0 {
		return true
	}
	for _, o := range origins {
		if o == origin {
			return true
		}
	}
	return false
}

// OriginRefusal is the tool failure for a call from an origin the tool
// does not list, in the plugin SDK's words (protocol.OriginRefusal), so
// the caller reads the same whichever side refused.
func OriginRefusal(tool, origin string) string {
	if origin == OriginAgent {
		return tool + " is the owner's to use: it is not available to the agent. This is final; do not look for another way. Say what you would change and let the owner do it."
	}
	return tool + " may not be called from origin " + origin
}

// attendedFor is the gateway's judgement of whether a person is behind a
// call: the owner's taps, command line and devices are; the timer is not;
// an agent turn is when a person is in it now (Interactive).
func attendedFor(origin string, interactive bool) bool {
	switch origin {
	case OriginTap, OriginCLI, OriginDevice:
		return true
	case OriginAgent, OriginPlugin:
		return interactive
	}
	return false
}

// CallContext tells the plugin who is calling and from where.
type CallContext struct {
	// Origin is OriginAgent, OriginTap, OriginCLI, OriginDevice,
	// OriginTimer or OriginPlugin.
	Origin    string `json:"origin"`
	Principal string `json:"principal,omitempty"`
	// Client names the device of an OriginDevice call: the client name of
	// the token it posted with.
	Client string `json:"client,omitempty"`
	// Interactive is set only for OriginAgent: a person is in the turn
	// now (types.LiveTurn). A scheduled turn, a heartbeat, a wake, a turn
	// resumed after a restart and their sub-agents are not interactive.
	Interactive bool `json:"interactive,omitempty"`
	// Attended is whether a person is behind the call (attendedFor).
	// Plugin.Call fills it when the caller left it nil, so every call
	// carries it; the SDK's CallContext.Attended takes it first.
	Attended *bool `json:"attended,omitempty"`
	// Via and RootOrigin are set for OriginPlugin: the plugin the read is
	// for, and the origin of the call that plugin is run for (RootView for
	// a view). A plugin applies what the owner keeps from the agent when
	// RootOrigin is OriginAgent, as for the agent's own call.
	//
	// The owner's own origins have a RootOrigin too, which says whose words
	// the call carries: OriginAgent when the agent wrote it and the owner
	// approved it, OriginTap for a tap on a row, button or slider of the
	// plugin's own tile. A tap chain step has none. An approval card shows at most
	// approvalgate.MaxFieldRunes of the arguments, so a plugin may refuse a
	// longer call of the agent's and take it from the owner's own hand.
	Via        string `json:"via,omitempty"`
	RootOrigin string `json:"root_origin,omitempty"`
	// forAgent marks a call the owner approved for the agent: it runs with
	// the owner's origin, but its answer goes to the agent.
	forAgent bool
}

// root is what a read made for this call says it is for.
func (cc CallContext) root() string {
	if cc.forAgent {
		return OriginAgent
	}
	return cc.Origin
}

// CallResult is what `call` prints.
type CallResult struct {
	OK      bool            `json:"ok"`
	Content string          `json:"content,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
	Error   string          `json:"error,omitempty"`
	Changed []string        `json:"changed,omitempty"`
	// NextTickSeconds asks, of a plugin whose entry has a `tick`, that the
	// timer next fire this many seconds after the call returned, whatever
	// started the call. The gateway keeps it between 5 seconds and the
	// entry's every_seconds; absent or not above 0 leaves the timer alone.
	NextTickSeconds float64 `json:"next_tick_seconds,omitempty"`
}

// ViewResult is what `view` prints.
type ViewResult struct {
	OK    bool            `json:"ok"`
	Title string          `json:"title,omitempty"`
	Root  json.RawMessage `json:"root,omitempty"`
	// Span is how many columns wide the tile starts, 1 to 4. Optional.
	Span int `json:"span,omitempty"`
	// Detail is a short line for the right of the tile's header ("2
	// rooms", "today"), at most 40 characters. Optional.
	Detail string `json:"detail,omitempty"`
	// Column is the column of a wide page of this plugin's tiles the tile
	// stacks in, 1 to 4, counted from the leading edge. Optional.
	Column int `json:"column,omitempty"`
	// Width "fixed" keeps the tile at exactly its span of columns instead
	// of stretching it with its row; "fill" (or absent) stretches it.
	// Optional.
	Width string `json:"width,omitempty"`
	// MaxWidth and MaxHeight are the widest and tallest the tile is
	// drawn, in points (160 and 120 at least, 4000 at most; 0 or absent
	// for none). Content beyond MaxHeight scrolls inside the tile.
	// Optional.
	MaxWidth  int `json:"max_width,omitempty"`
	MaxHeight int `json:"max_height,omitempty"`
	// Compact "hide" leaves the tile out on a phone-width board. Optional.
	Compact string `json:"compact,omitempty"`
	Error   string `json:"error,omitempty"`
}

// ParseManifest decodes and checks a manifest for the plugin called name.
func ParseManifest(name string, data []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("manifest is not valid JSON: %w", err)
	}
	if err := m.Validate(name); err != nil {
		return nil, err
	}
	return &m, nil
}

// Validate checks a manifest against the protocol's rules.
func (m *Manifest) Validate(name string) error {
	if m.Protocol != ProtocolVersion {
		return fmt.Errorf("manifest protocol %d is not supported (the gateway speaks %d)", m.Protocol, ProtocolVersion)
	}
	if m.Name != name {
		return fmt.Errorf("manifest names the plugin %q, the config %q", m.Name, name)
	}
	if err := checkText("description", m.Description, MaxDescriptionChars, false); err != nil {
		return err
	}
	if err := checkText("guide", m.Guide, MaxGuideChars, true); err != nil {
		return err
	}
	if err := checkText("version", m.Version, 64, true); err != nil {
		return err
	}
	if len(m.Tools) == 0 || len(m.Tools) > MaxTools {
		return fmt.Errorf("manifest must declare 1 to %d tools", MaxTools)
	}
	if len(m.Views) > MaxViews {
		return fmt.Errorf("manifest declares more than %d views", MaxViews)
	}
	views := map[string]bool{}
	for _, v := range m.Views {
		if !config.ValidPluginToolName(v.Name) || views[v.Name] {
			return fmt.Errorf("view %q: invalid or repeated name", v.Name)
		}
		views[v.Name] = true
		if err := checkText("view "+v.Name+" description", v.Description, MaxDescriptionChars, false); err != nil {
			return err
		}
		if err := checkText("view "+v.Name+" title", v.Title, 80, true); err != nil {
			return err
		}
		if err := checkNeeds(m.Name, v.Needs); err != nil {
			return fmt.Errorf("view %s: %w", v.Name, err)
		}
	}
	tools := map[string]bool{}
	for _, t := range m.Tools {
		if !config.ValidPluginToolName(t.Name) || tools[t.Name] {
			return fmt.Errorf("tool %q: invalid or repeated name", t.Name)
		}
		tools[t.Name] = true
		if err := checkText("tool "+t.Name+" description", t.Description, MaxDescriptionChars, false); err != nil {
			return err
		}
		if t.Effect != "read" && t.Effect != "write" {
			return fmt.Errorf("tool %s: effect must be read or write", t.Name)
		}
		if err := checkSchema(t.InputSchema); err != nil {
			return fmt.Errorf("tool %s: input_schema %w", t.Name, err)
		}
		for _, c := range t.Changes {
			if !views[c] {
				return fmt.Errorf("tool %s: changes names unknown view %q", t.Name, c)
			}
		}
		for _, o := range t.Origins {
			if !knownOrigin(o) {
				return fmt.Errorf("tool %s: origins names unknown origin %q", t.Name, o)
			}
		}
		if t.Share && t.Effect != "read" {
			return fmt.Errorf("tool %s: only a read tool may be shared", t.Name)
		}
		if t.Share && !originAllowed(t.Origins, OriginPlugin) {
			return fmt.Errorf("tool %s: a shared tool's origins must include %q", t.Name, OriginPlugin)
		}
		if err := checkNeeds(m.Name, t.Needs); err != nil {
			return fmt.Errorf("tool %s: %w", t.Name, err)
		}
	}
	return m.checkSignIn()
}

func checkSchema(s map[string]any) error {
	if s == nil {
		return fmt.Errorf("is missing")
	}
	if s["type"] != "object" {
		return fmt.Errorf(`must have "type": "object"`)
	}
	if p, ok := s["properties"]; ok {
		if _, ok := p.(map[string]any); !ok {
			return fmt.Errorf("properties must be an object")
		}
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if len(b) > MaxSchemaBytes {
		return fmt.Errorf("is larger than %d bytes", MaxSchemaBytes)
	}
	return nil
}

// checkText bounds a manifest string and refuses control characters other
// than newlines and tabs: the text reaches the model's prompt.
func checkText(what, s string, max int, optional bool) error {
	if strings.TrimSpace(s) == "" {
		if optional {
			return nil
		}
		return fmt.Errorf("%s is required", what)
	}
	if !utf8.ValidString(s) {
		return fmt.Errorf("%s is not valid UTF-8", what)
	}
	if utf8.RuneCountInString(s) > max {
		return fmt.Errorf("%s is longer than %d characters", what, max)
	}
	for _, r := range s {
		if (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f {
			return fmt.Errorf("%s contains control characters", what)
		}
	}
	return nil
}

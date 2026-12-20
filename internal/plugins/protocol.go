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
	MaxViews            = 16
	MaxDescriptionChars = 1024
	MaxGuideChars       = 4000
	MaxSchemaBytes      = 16 << 10
	MaxErrorChars       = 2000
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
}

// View is a scene a plugin can draw for rich clients.
type View struct {
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description"`
	// Sheet marks a view drawn with arguments when a row of one of the
	// plugin's tiles opens it (surface/list_sheet.go). It is never a tile.
	Sheet bool `json:"sheet,omitempty"`
}

// SheetCapability is what the gateway lists in ViewRequest.Supports: it
// opens sheets, so a view may give rows a `sheet` and an `input_text`.
const SheetCapability = "surface.sheet.v1"

// RichCapability is listed there too: the gateway accepts the scene
// additions of surface/rich_nodes.go in a view (row thumbnails and
// columns, buttons that open sheets, chips and the rest) and rewrites
// them for the clients that do not draw them.
const RichCapability = "surface.rich.v1"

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
}

// CallRequest is written to the plugin's stdin for `call`.
type CallRequest struct {
	Protocol int            `json:"protocol"`
	Tool     string         `json:"tool"`
	Args     map[string]any `json:"args"`
	Context  CallContext    `json:"context"`
}

// The origins of a call.
const (
	OriginAgent = "agent" // a model turn
	OriginTap   = "tap"   // a swipe on a row of the plugin's home tile
	OriginCLI   = "cli"   // conduit plugins call
	// OriginDevice is a body one of the owner's devices posted to
	// POST /api/plugins/<name>/ingest or .../query.
	OriginDevice = "device"
	OriginTimer  = "timer" // the gateway's timer (config tick)
)

// CallContext tells the plugin who is calling and from where.
type CallContext struct {
	// Origin is OriginAgent, OriginTap, OriginCLI, OriginDevice or
	// OriginTimer.
	Origin    string `json:"origin"`
	Principal string `json:"principal,omitempty"`
	// Client names the device of an OriginDevice call: the client name of
	// the token it posted with.
	Client string `json:"client,omitempty"`
	// Interactive is set only for OriginAgent: a person is in the turn
	// now (types.LiveTurn). A scheduled turn, a heartbeat, a wake, a turn
	// resumed after a restart and their sub-agents are not interactive.
	Interactive bool `json:"interactive,omitempty"`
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
	}
	return nil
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

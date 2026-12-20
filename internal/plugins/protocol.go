// Package plugins runs external programs that add tools to the agent
// (docs/plugins.md).
//
// A plugin is an executable named in the config's `plugins` section. The
// gateway runs it once per request, without a shell, with a small
// environment, a timeout and bounded output, and speaks protocol 1 with it:
//
//	<path> <args...> manifest       → Manifest on stdout
//	<path> <args...> call <tool>    → CallRequest on stdin, CallResult on stdout
//	<path> <args...> view <name>    → ViewResult on stdout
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
	// Origins lists the call origins the tool accepts (see the origin
	// constants). Empty lets anyone call. The gateway refuses a call from
	// another origin before the plugin runs, and the plugin checks again
	// itself. A gateway from before the field ignored it, so a plugin
	// must never rely on the gateway alone.
	Origins []string `json:"origins,omitempty"`
	// DataInMessage asks the engine to render the call's `data` for the
	// model alongside the text, for tools whose useful answer lives in
	// the structured result. Without it a tool that puts only a count in
	// the text leaves the model blind to the hits.
	DataInMessage bool `json:"data_in_message,omitempty"`
}

// View is a scene a plugin can draw for rich clients.
type View struct {
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description"`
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
)

// CallContext tells the plugin who is calling and from where.
type CallContext struct {
	// Origin is OriginAgent, OriginTap or OriginCLI.
	Origin    string `json:"origin"`
	Principal string `json:"principal,omitempty"`
	// Interactive is true for an agent turn a person is in now, and left
	// out of every other turn (a scheduled turn, a heartbeat, a wake,
	// their sub-agents) and of every other origin: it is never sent as
	// false. Plugins with TurnsMarked read it through
	// protocol.CallContext.Attended; without it such a plugin sees every
	// call as unattended. Nothing sets it before the plugin's protocol
	// 1.1.
	Interactive *bool `json:"interactive,omitempty"`
	// Attended is the gateway's own judgement for origins it runs
	// without a model: the agent keeps the Interactive rule, the timer is
	// never attended, the owner's taps and the command line always are.
	// A plugin's Attended method takes this mark first, so a plugin need
	// not re-derive what the gateway knows.
	Attended *bool `json:"attended,omitempty"`
}

// CallResult is what `call` prints.
type CallResult struct {
	OK      bool            `json:"ok"`
	Content string          `json:"content,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
	Error   string          `json:"error,omitempty"`
	Changed []string        `json:"changed,omitempty"`
}

// ViewResult is what `view` prints.
type ViewResult struct {
	OK    bool            `json:"ok"`
	Title string          `json:"title,omitempty"`
	Root  json.RawMessage `json:"root,omitempty"`
	Error string          `json:"error,omitempty"`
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

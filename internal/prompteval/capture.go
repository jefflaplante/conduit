// Package prompteval measures the system prompt and the tool schemas.
//
// internal/eval scores conversations, but its live mode sends a two-line
// system message and no tools, so no change to the prompt or a schema can
// move its numbers. This package works on what a build really sends:
//
//   - Capture runs a conduit binary against a fake model in a throwaway
//     directory and keeps the system prompt, the per-turn text around the
//     user's message and the tools array of a real chat turn. The binary is
//     a black box, so any two versions can be captured and compared.
//   - Run sends the cases (cases/*.yaml) to a real model once per capture
//     and trial. Tool calls are never executed: each is checked against the
//     capture's own schema and answered from the case's script.
//   - Speed replays one fixed conversation with an advancing clock and
//     reads the provider's own cached-token counts and time to first token.
//   - Compare says what changed, with a confidence interval, and says so
//     when the difference is inside the noise.
//
// See docs/prompt-eval.md.
package prompteval

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"conduit/internal/ai"
)

// CaptureFormat is the version of the capture file.
const CaptureFormat = 1

// Placeholders stand for the parts of a captured prompt that depend on when
// and where it was captured.
const (
	clockPlaceholder     = "{{clock}}"
	datePlaceholder      = "{{date}}"
	modelPlaceholder     = "{{model}}"
	workspacePlaceholder = "/workspace"
)

// clockLayout is how the prompt's Time Context section prints the time.
const clockLayout = "Mon 2006-01-02 15:04 MST"

var (
	// clockRE is the prompt's own clock line.
	clockRE = regexp.MustCompile(`\b(Mon|Tue|Wed|Thu|Fri|Sat|Sun) \d{4}-\d{2}-\d{2} \d{2}:\d{2} [A-Z]{2,5}\b`)
	hostRE  = regexp.MustCompile(`(?i)\b(host[:=] ?)[^\s|,;)]+`)
)

// Capture is what one build sends to the model for a chat turn.
type Capture struct {
	Format     int       `json:"format"`
	Label      string    `json:"label"`
	Version    string    `json:"version,omitempty"` // the binary's own version line
	Workspace  string    `json:"workspace"`         // "synthetic" or "custom"
	CapturedAt time.Time `json:"captured_at"`

	// System is the system message. A placeholder in it that changes
	// between turns makes the whole conversation after it a cache miss.
	System string `json:"system"`
	// UserPrefix and UserSuffix are the text the build puts around the
	// current user message.
	UserPrefix string `json:"user_prefix,omitempty"`
	UserSuffix string `json:"user_suffix,omitempty"`

	MaxTokens int       `json:"max_tokens"`
	Tools     []ai.Tool `json:"tools"`
	// OnDemand are the plugin tools that are not in Tools: the tool Plugin
	// describes and calls them.
	OnDemand []ai.Tool `json:"on_demand,omitempty"`
}

// render fills the placeholders for one request.
func render(s, model string, now time.Time) string {
	s = strings.ReplaceAll(s, modelPlaceholder, model)
	s = strings.ReplaceAll(s, clockPlaceholder, now.Format(clockLayout))
	return strings.ReplaceAll(s, datePlaceholder, now.Format("2006-01-02"))
}

// SystemAt is the system message for a model at a given time.
func (c *Capture) SystemAt(model string, now time.Time) string { return render(c.System, model, now) }

// UserAt is the current user message as the build sends it at a given time.
func (c *Capture) UserAt(text, model string, now time.Time) string {
	return render(c.UserPrefix, model, now) + text + render(c.UserSuffix, model, now)
}

// ClockInSystem reports whether the system message changes every minute.
func (c *Capture) ClockInSystem() bool { return strings.Contains(c.System, clockPlaceholder) }

// ToolChars is the size of the tools array as sent.
func (c *Capture) ToolChars() int {
	n := 0
	for _, t := range c.Tools {
		n += toolChars(t)
	}
	return n
}

func toolChars(t ai.Tool) int {
	params, _ := json.Marshal(t.Parameters)
	return len(t.Name) + len(t.Description) + len(params)
}

// Hash identifies what the model sees, not when it was captured.
func (c *Capture) Hash() string {
	h := sha256.New()
	enc := json.NewEncoder(h)
	_ = enc.Encode([]string{c.System, c.UserPrefix, c.UserSuffix})
	_ = enc.Encode(c.Tools)
	if len(c.OnDemand) > 0 {
		_ = enc.Encode(c.OnDemand)
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// tool finds a tool a call may name. An on-demand one is found too: the
// gateway runs it under its own name as well.
func (c *Capture) tool(name string) (ai.Tool, bool) {
	for _, list := range [][]ai.Tool{c.Tools, c.OnDemand} {
		for _, t := range list {
			if t.Name == name {
				return t, true
			}
		}
	}
	return ai.Tool{}, false
}

// normalize replaces what depends on the capture run: its directories, the
// clock, today's date and the host name.
func normalize(s, dir, host string, now time.Time) string {
	s = strings.ReplaceAll(s, dir+"/workspace", workspacePlaceholder)
	s = strings.ReplaceAll(s, dir, "/conduit")
	s = strings.ReplaceAll(s, captureModel, modelPlaceholder)
	s = clockRE.ReplaceAllString(s, clockPlaceholder)
	for _, day := range []time.Time{now, now.AddDate(0, 0, 1)} { // a run across midnight
		s = strings.ReplaceAll(s, day.Format("2006-01-02"), datePlaceholder)
	}
	if host != "" {
		s = hostRE.ReplaceAllStringFunc(s, func(m string) string { return strings.ReplaceAll(m, host, "gateway") })
	}
	return s
}

// SaveCapture writes a capture. A capture of the owner's own workspace holds
// their files, so the file is readable by them only.
func SaveCapture(path string, c *Capture) error {
	raw, err := json.MarshalIndent(c, "", " ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

// LoadCapture reads a capture file.
func LoadCapture(path string) (*Capture, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c := &Capture{}
	if err := json.Unmarshal(raw, c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if c.Format != CaptureFormat {
		return nil, fmt.Errorf("%s: capture format %d, this build reads %d", path, c.Format, CaptureFormat)
	}
	if c.System == "" || len(c.Tools) == 0 {
		return nil, fmt.Errorf("%s: no system prompt or no tools in it", path)
	}
	return c, nil
}

package config

import (
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// PluginsConfig is the `plugins` section: external programs that add
// tools to the agent (internal/plugins, docs/plugins.md). Each entry names
// an executable that speaks the Conduit plugin protocol; the gateway runs
// it once per request and never through a shell.
//
// A plugin runs code on this host with the gateway's user, so the section
// is the owner's alone: update_config refuses every plugins key and the
// config editor shows them locked.
type PluginsConfig struct {
	Entries []PluginEntry `json:"entries,omitempty"`
}

// PluginEntry declares one plugin.
type PluginEntry struct {
	// Name is the plugin's name, also the prefix of its tool names
	// (<name>_<tool>): 1-24 lower-case letters and digits, starting with
	// a letter. It must match the name in the plugin's manifest.
	Name string `json:"name"`
	// Path is the executable's absolute path ("~/" allowed). It must be
	// a regular file that only its owner may write.
	Path string `json:"path" cfg:"path"`
	// Args come before the protocol verb (default ["conduit"]):
	// <path> <args...> manifest | call <tool> | view <name>.
	Args []string `json:"args,omitempty"`
	// Env is added to the plugin's environment, which otherwise holds
	// only PATH, HOME, USER, LANG, TZ and TMPDIR. Values expand ${VAR}.
	Env map[string]string `json:"env,omitempty"`
	// Dir is the working directory (default: the executable's directory).
	Dir string `json:"dir,omitempty" cfg:"path"`
	// TimeoutSeconds bounds one call (default 30, at most 300).
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	// Tools lists the plugin tools to register; empty registers them all.
	Tools []string `json:"tools,omitempty"`
	// Tiles lists the plugin's views to keep on the owner's home screen,
	// in order. The gateway draws each from the plugin (tile id
	// plugin.<name>.<view>), redraws it when a call reports the view
	// changed and every few minutes, and runs the plugin's own tools for
	// the swipes its rows offer, with no agent turn.
	Tiles []string `json:"tiles,omitempty"`
	// Page names the home page the tiles are put on, in the order of
	// `tiles` (1-40 characters, not a number). The page is made when it is
	// missing. A tile the owner later moves stays where they put it.
	// Empty: the first page.
	Page string `json:"page,omitempty"`
	// Tick has the gateway call one of the plugin's tools on a timer, for
	// a plugin with work that comes due (a schedule, a hold that ends).
	// The call has origin "timer" and principal "system".
	Tick *PluginTick `json:"tick,omitempty"`
	// TrustedOutput skips the untrusted-content envelope around the
	// plugin's results. Leave it off unless every word the plugin returns
	// was written by the owner.
	TrustedOutput bool `json:"trusted_output,omitempty"`
	// Disabled keeps the entry without loading it.
	Disabled bool `json:"disabled,omitempty"`
}

// PluginTick is an entry's timer: the tool to call and how often.
type PluginTick struct {
	// Tool is the plugin's tool name (without the plugin prefix).
	Tool string `json:"tool"`
	// EverySeconds is the time between calls, 30 to 3600.
	EverySeconds int `json:"every_seconds"`
}

// Plugin limits shared with internal/plugins.
const (
	PluginMinTickSeconds        = 30
	PluginMaxTickSeconds        = 3600
	PluginDefaultTimeoutSeconds = 30
	PluginMaxTimeoutSeconds     = 300
	PluginMaxEntries            = 32
	PluginMaxTiles              = 8
	PluginMaxPageName           = 40
)

var (
	pluginNameRe     = regexp.MustCompile(`^[a-z][a-z0-9]{0,23}$`)
	pluginToolNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	pluginEnvNameRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// ValidPluginName reports whether s may name a plugin.
func ValidPluginName(s string) bool { return pluginNameRe.MatchString(s) }

// ValidPluginToolName reports whether s may name a plugin's tool.
func ValidPluginToolName(s string) bool { return pluginToolNameRe.MatchString(s) }

// Timeout is the entry's per-call bound in seconds.
func (e PluginEntry) Timeout() int {
	if e.TimeoutSeconds <= 0 {
		return PluginDefaultTimeoutSeconds
	}
	return e.TimeoutSeconds
}

// CommandArgs is what comes before the protocol verb.
func (e PluginEntry) CommandArgs() []string {
	if e.Args == nil {
		return []string{"conduit"}
	}
	return e.Args
}

// Validate checks the section's shape. It does not look at the files: a
// missing executable is reported when the gateway loads plugins, and the
// gateway still starts.
func (c *PluginsConfig) Validate() error {
	if len(c.Entries) > PluginMaxEntries {
		return fmt.Errorf("plugins: at most %d entries", PluginMaxEntries)
	}
	seen := map[string]bool{}
	for i, e := range c.Entries {
		at := fmt.Sprintf("plugins.entries[%d]", i)
		if !ValidPluginName(e.Name) {
			return fmt.Errorf("%s: name %q must be 1-24 lower-case letters and digits, starting with a letter", at, e.Name)
		}
		if seen[e.Name] {
			return fmt.Errorf("%s: name %q is used twice", at, e.Name)
		}
		seen[e.Name] = true
		if e.Path == "" || !filepath.IsAbs(e.Path) {
			return fmt.Errorf("%s (%s): path must be absolute", at, e.Name)
		}
		if e.Dir != "" && !filepath.IsAbs(e.Dir) {
			return fmt.Errorf("%s (%s): dir must be absolute", at, e.Name)
		}
		if e.TimeoutSeconds < 0 || e.TimeoutSeconds > PluginMaxTimeoutSeconds {
			return fmt.Errorf("%s (%s): timeout_seconds must be between 1 and %d", at, e.Name, PluginMaxTimeoutSeconds)
		}
		for _, t := range e.Tools {
			if !ValidPluginToolName(t) {
				return fmt.Errorf("%s (%s): tools: %q is not a valid tool name", at, e.Name, t)
			}
		}
		if len(e.Tiles) > PluginMaxTiles {
			return fmt.Errorf("%s (%s): tiles: at most %d", at, e.Name, PluginMaxTiles)
		}
		tiles := map[string]bool{}
		for _, v := range e.Tiles {
			if !ValidPluginToolName(v) {
				return fmt.Errorf("%s (%s): tiles: %q is not a valid view name", at, e.Name, v)
			}
			if tiles[v] {
				return fmt.Errorf("%s (%s): tiles: %q is listed twice", at, e.Name, v)
			}
			tiles[v] = true
		}
		if e.Page != "" {
			if len(e.Tiles) == 0 {
				return fmt.Errorf("%s (%s): page: is only for an entry with tiles", at, e.Name)
			}
			if err := validPluginPage(e.Page); err != nil {
				return fmt.Errorf("%s (%s): page: %v", at, e.Name, err)
			}
		}
		if t := e.Tick; t != nil {
			if !ValidPluginToolName(t.Tool) {
				return fmt.Errorf("%s (%s): tick: tool %q is not a valid tool name", at, e.Name, t.Tool)
			}
			if t.EverySeconds < PluginMinTickSeconds || t.EverySeconds > PluginMaxTickSeconds {
				return fmt.Errorf("%s (%s): tick: every_seconds must be between %d and %d", at, e.Name, PluginMinTickSeconds, PluginMaxTickSeconds)
			}
		}
		for k := range e.Env {
			if !pluginEnvNameRe.MatchString(k) {
				return fmt.Errorf("%s (%s): env: %q is not a valid variable name", at, e.Name, k)
			}
		}
	}
	return nil
}

// validPluginPage checks an entry's page name: what the home screen
// accepts as a page name, written as it will be shown.
func validPluginPage(name string) error {
	if name != strings.TrimSpace(name) || len([]rune(name)) > PluginMaxPageName {
		return fmt.Errorf("%q must be 1-%d characters with no space at either end", name, PluginMaxPageName)
	}
	for _, r := range name {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || (unicode.IsSpace(r) && r != ' ') {
			return fmt.Errorf("%q has a character that cannot be shown", name)
		}
	}
	if _, err := strconv.Atoi(name); err == nil {
		return fmt.Errorf("%q is a number, which always means a page position: give the page a name with a letter in it", name)
	}
	return nil
}

// IsPluginsKey reports whether path (a config key split on dots) is in
// the plugins section, which update_config refuses: a plugin entry names
// a program the gateway will run.
func IsPluginsKey(path []string) bool {
	return len(path) > 0 && strings.EqualFold(path[0], "plugins")
}

// PluginsChanged reports whether the plugins section differs between two
// parsed configs.
func PluginsChanged(old, next *Config) bool {
	if old == nil || next == nil {
		return old != next
	}
	return !pluginsEqual(old.Plugins, next.Plugins)
}

// pluginsEqual compares sections; Args nil (the default) and [] differ.
func pluginsEqual(a, b PluginsConfig) bool { return reflect.DeepEqual(a, b) }

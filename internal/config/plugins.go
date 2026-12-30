package config

import (
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"conduit/internal/surface"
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
	// HomeTiles names the tiles that stay on the first page although the
	// entry has a `page`: a compact tile for the home page beside a page
	// of the plugin's own. Each must be listed in `tiles`.
	HomeTiles []string `json:"home_tiles,omitempty"`
	// HouseholdViews names the tiles every household member with a home
	// screen (guests excepted) is shown a copy of: buttons are
	// removed, devices granted to the member still work. Each must be
	// listed in `tiles`. The copy shows what the owner's tile shows, with
	// the owner's data: leave out a journal, food, training or health.
	HouseholdViews []string `json:"household_views,omitempty"`
	// PageLayout is how clients that lay out tiles arrange the entry's
	// page (surface.PageLayout: master or columns; grid is the default).
	// Applied when the gateway makes the page, and at start to a page
	// that has no layout; never over one the agent set. Needs `page`.
	PageLayout *surface.PageLayout `json:"page_layout,omitempty"`
	// Ingest lets the owner's devices post data to one of the plugin's
	// tools over HTTP, with no agent turn: POST /api/plugins/<name>/ingest
	// (owner tokens only) calls the tool once with the request body as its
	// arguments and origin "device".
	Ingest *PluginIngest `json:"ingest,omitempty"`
	// Query lets the owner's devices ask one of the plugin's read tools a
	// question over HTTP, with no agent turn: POST /api/plugins/<name>/query
	// (owner tokens only) calls the tool once with the request body as its
	// arguments and origin "device", and answers with the tool's data.
	Query *PluginQuery `json:"query,omitempty"`
	// DeviceTools names more of the plugin's tools the owner's devices may
	// call over HTTP, with no agent turn: POST
	// /api/plugins/<name>/call/<tool> (owner tokens only) calls the tool
	// once with the request body as its arguments and origin "device", and
	// answers with the tool's data. A tool that is not listed is not
	// reachable there.
	DeviceTools []string `json:"device_tools,omitempty"`
	// PrivateData gives the plugin a directory of its own,
	// <data_dir>/plugin-data/<name> (mode 0700), named to it as
	// CONDUIT_PLUGIN_DATA. The agent's file tools refuse the directory,
	// Bash refuses commands that name it, and `conduit backup` leaves it
	// out unless asked (see `backup`).
	PrivateData bool `json:"private_data,omitempty"`
	// Backup keeps this plugin's private directory in every backup:
	// `conduit backup create` and the scheduled backup archive
	// <data_dir>/plugin-data/<name> (databases as consistent snapshots)
	// and a restore puts it back. With `members` "own" the members'
	// directories of this plugin are kept too. Only for an entry with `private_data`.
	// The archive then holds what the plugin keeps, in the clear.
	Backup bool `json:"backup,omitempty"`
	// Tick has the gateway call one of the plugin's tools on a timer, for
	// a plugin with work that comes due (a schedule, a hold that ends).
	// The call has origin "timer" and principal "system".
	Tick *PluginTick `json:"tick,omitempty"`
	// OnDemand keeps the parameters of this plugin's tools out of the
	// owner's requests to the model: they are named in the one tool
	// "Plugin", which describes and calls them when they are needed. The
	// plugin's guide stays in the prompt, and nothing else changes (taps,
	// chains, members and the tool policy see the tools as before).
	OnDemand bool `json:"on_demand,omitempty"`
	// TrustedOutput skips the untrusted-content envelope around the
	// plugin's results. Leave it off unless every word the plugin returns
	// was written by the owner.
	TrustedOutput bool `json:"trusted_output,omitempty"`
	// Reads is the owner's consent for this plugin to be given data of
	// other plugins, as "<plugin>.<tool>": the gateway reads the tool for
	// it, when the other plugin shares it, before a call or a view that
	// declares the need. A need not listed here is not read.
	Reads []string `json:"reads,omitempty"`
	// Members says what household members get of this plugin: "off" (the
	// default) nothing; "shared" the tools named in `member_tools`, run on
	// the owner's one instance and data; "own" an instance per member, the
	// same program with a private directory of its own,
	// <data_dir>/members/<id>/plugin-data/<name>, and none of the owner's
	// `env`, `args` or `dir` (needs `private_data`). A member also needs
	// the plugin switched on: `conduit member set <name> --plugins a,b`.
	// Guests never have plugins.
	Members string `json:"members,omitempty" validate:"enum=off|shared|own"`
	// MemberTools names the plugin tools members may call. With `members`
	// "shared" it is required, and every tool named answers a member with
	// the owner's data. With "own" it narrows what the member's own
	// instance offers (empty: every tool the entry registers).
	MemberTools []string `json:"member_tools,omitempty"`
	// MemberTiles names the tiles a member's own instance (`members`
	// "own") puts on their home screen, each listed in `tiles`; empty:
	// all of them. Leave out one that `household_views` already shows
	// them.
	MemberTiles []string `json:"member_tiles,omitempty"`
	// MemberEnv is added to the environment of a member's own instance
	// (`members` "own"), which otherwise holds only PATH, LANG, LC_ALL and
	// TZ, with HOME and TMPDIR inside its private directory. The entry's
	// `env` never reaches it: name here what it needs, and no file or
	// credential of the owner's. Values expand ${VAR}.
	MemberEnv map[string]string `json:"member_env,omitempty"`
	// MemberArgs come before the protocol verb for a member's own instance
	// (default ["conduit"]). Required with `members` "own" when the entry
	// has `args`, which may name the owner's files.
	MemberArgs []string `json:"member_args,omitempty"`
	// MemberConsent keeps a member's own instance from starting until that
	// member has accepted, in their own chat (/plugins), a notice that the
	// data is kept on the owner's server and that the server's owner could
	// technically read it. Set it for food, training and health plugins.
	// Only with `members` "own".
	MemberConsent bool `json:"member_consent,omitempty"`
	// Disabled keeps the entry without loading it.
	Disabled bool `json:"disabled,omitempty"`
}

// The values of an entry's `members`.
const (
	PluginMembersOff    = "off"
	PluginMembersShared = "shared"
	PluginMembersOwn    = "own"
)

// PluginPathsTool is the tool every SDK plugin has that reports where its
// files are. Members are never offered it: it describes the server.
const PluginPathsTool = "paths"

// MemberMode is the entry's `members`, "off" when it is not set.
func (e PluginEntry) MemberMode() string {
	if e.Members == "" {
		return PluginMembersOff
	}
	return e.Members
}

// validateMembers checks the member_* settings.
func (e PluginEntry) validateMembers() error {
	mode := e.MemberMode()
	switch mode {
	case PluginMembersOff, PluginMembersShared, PluginMembersOwn:
	default:
		return fmt.Errorf("members: %q is not off, shared or own", e.Members)
	}
	if mode != PluginMembersOwn {
		switch {
		case len(e.MemberEnv) > 0:
			return fmt.Errorf("member_env: is only for an entry with members \"own\"")
		case e.MemberArgs != nil:
			return fmt.Errorf("member_args: is only for an entry with members \"own\"")
		case e.MemberConsent:
			return fmt.Errorf("member_consent: is only for an entry with members \"own\"")
		}
	}
	seen := map[string]bool{}
	for _, t := range e.MemberTools {
		if err := e.checkToolRef(t); err != nil {
			return fmt.Errorf("member_tools: %v", err)
		}
		if t == PluginPathsTool {
			return fmt.Errorf("member_tools: %q tells where files are on this server and is never offered to members", t)
		}
		if seen[t] {
			return fmt.Errorf("member_tools: %q is listed twice", t)
		}
		seen[t] = true
	}
	if len(e.MemberTiles) > 0 && mode != PluginMembersOwn {
		return fmt.Errorf("member_tiles: is only for an entry with members \"own\"")
	}
	seen = map[string]bool{}
	for _, v := range e.MemberTiles {
		if !slices.Contains(e.Tiles, v) {
			return fmt.Errorf("member_tiles: %q is not listed in tiles", v)
		}
		if seen[v] {
			return fmt.Errorf("member_tiles: %q is listed twice", v)
		}
		seen[v] = true
	}
	switch mode {
	case PluginMembersOff:
		if len(e.MemberTools) > 0 {
			return fmt.Errorf("member_tools: is only for an entry with members \"shared\" or \"own\"")
		}
	case PluginMembersShared:
		if len(e.MemberTools) == 0 {
			return fmt.Errorf("members: \"shared\" needs member_tools, the tools members may call on your data")
		}
	case PluginMembersOwn:
		if !e.PrivateData {
			return fmt.Errorf("members: \"own\" needs private_data")
		}
		if len(e.Args) > 0 && e.MemberArgs == nil {
			return fmt.Errorf("members: \"own\" with args needs member_args, the arguments for a member's instance (they must not name your files)")
		}
	}
	for k := range e.MemberEnv {
		if err := checkMemberEnvName(k); err != nil {
			return err
		}
	}
	return nil
}

// checkMemberEnvName refuses the variables that would point a member's
// instance out of its own directory.
func checkMemberEnvName(k string) error {
	if !pluginEnvNameRe.MatchString(k) {
		return fmt.Errorf("member_env: %q is not a valid variable name", k)
	}
	if strings.HasPrefix(k, "CONDUIT_") || k == "HOME" || k == "TMPDIR" {
		return fmt.Errorf("member_env: %s is set by the gateway for each member", k)
	}
	return nil
}

// MayRead reports whether the entry consents to reading tool of plugin.
func (e PluginEntry) MayRead(plugin, tool string) bool {
	for _, r := range e.Reads {
		if r == plugin+"."+tool {
			return true
		}
	}
	return false
}

// PluginIngest is an entry's `ingest` setting.
type PluginIngest struct {
	// Tool is the plugin tool a posted body is handed to. It must be one
	// the entry registers.
	Tool string `json:"tool"`
	// MaxBytes bounds one request body (default 1 MiB, at most 4 MiB).
	MaxBytes int `json:"max_bytes,omitempty"`
}

// Limit is the largest body the endpoint accepts, in bytes.
func (i *PluginIngest) Limit() int {
	if i == nil || i.MaxBytes <= 0 {
		return PluginIngestDefaultBytes
	}
	return i.MaxBytes
}

// PluginQuery is an entry's `query` setting.
type PluginQuery struct {
	// Tool is the plugin tool a posted question is handed to. It must be
	// one the entry registers and the manifest declares `effect: "read"`.
	Tool string `json:"tool"`
	// MaxBytes bounds one request body (default 1 MiB, at most 4 MiB).
	MaxBytes int `json:"max_bytes,omitempty"`
}

// Limit is the largest body the endpoint accepts, in bytes.
func (q *PluginQuery) Limit() int {
	if q == nil || q.MaxBytes <= 0 {
		return PluginIngestDefaultBytes
	}
	return q.MaxBytes
}

// PluginDataDirName is the directory under the data directory that holds
// the private directories of plugins with `private_data`.
const PluginDataDirName = "plugin-data"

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
	PluginMaxTiles              = 16
	PluginMaxReads              = 32
	PluginMaxDeviceTools        = 32
	// The default and the largest max_bytes of `ingest` and of `query`.
	PluginIngestDefaultBytes = 1 << 20
	PluginIngestMaxBytes     = 4 << 20
	PluginMaxPageName        = 40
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
		if e.PageLayout != nil {
			if e.Page == "" {
				return fmt.Errorf("%s (%s): page_layout: is only for an entry with a page", at, e.Name)
			}
			if _, err := surface.CheckPageLayout(e.PageLayout); err != nil {
				return fmt.Errorf("%s (%s): page_layout: %v", at, e.Name, err)
			}
		}
		if len(e.HomeTiles) > 0 && e.Page == "" {
			return fmt.Errorf("%s (%s): home_tiles: is only for an entry with a page", at, e.Name)
		}
		home := map[string]bool{}
		for _, v := range e.HomeTiles {
			if !tiles[v] {
				return fmt.Errorf("%s (%s): home_tiles: %q is not listed in tiles", at, e.Name, v)
			}
			if home[v] {
				return fmt.Errorf("%s (%s): home_tiles: %q is listed twice", at, e.Name, v)
			}
			home[v] = true
		}
		household := map[string]bool{}
		for _, v := range e.HouseholdViews {
			if !tiles[v] {
				return fmt.Errorf("%s (%s): household_views: %q is not listed in tiles", at, e.Name, v)
			}
			if household[v] {
				return fmt.Errorf("%s (%s): household_views: %q is listed twice", at, e.Name, v)
			}
			if id := surface.SharedTilePrefix + surface.PluginTileID(e.Name, v); !surface.ValidID(id) {
				return fmt.Errorf("%s (%s): household_views: %q: the plugin's and the view's names are too long together to share", at, e.Name, v)
			}
			household[v] = true
		}
		if in := e.Ingest; in != nil {
			if err := validPluginPost(at, e, "ingest", in.Tool, in.MaxBytes); err != nil {
				return err
			}
		}
		if q := e.Query; q != nil {
			if err := validPluginPost(at, e, "query", q.Tool, q.MaxBytes); err != nil {
				return err
			}
		}
		if len(e.DeviceTools) > PluginMaxDeviceTools {
			return fmt.Errorf("%s (%s): device_tools: at most %d", at, e.Name, PluginMaxDeviceTools)
		}
		device := map[string]bool{}
		for _, t := range e.DeviceTools {
			if err := validPluginPost(at, e, "device_tools", t, 0); err != nil {
				return err
			}
			if device[t] {
				return fmt.Errorf("%s (%s): device_tools: %q is listed twice", at, e.Name, t)
			}
			device[t] = true
		}
		if len(e.Reads) > PluginMaxReads {
			return fmt.Errorf("%s (%s): reads: at most %d", at, e.Name, PluginMaxReads)
		}
		reads := map[string]bool{}
		for _, r := range e.Reads {
			plugin, tool, ok := strings.Cut(r, ".")
			if !ok || !ValidPluginName(plugin) || !ValidPluginToolName(tool) {
				return fmt.Errorf("%s (%s): reads: %q is not a plugin's tool, as \"vitals.series\"", at, e.Name, r)
			}
			if plugin == e.Name {
				return fmt.Errorf("%s (%s): reads: %q is the plugin's own tool", at, e.Name, r)
			}
			if reads[r] {
				return fmt.Errorf("%s (%s): reads: %q is listed twice", at, e.Name, r)
			}
			reads[r] = true
		}
		if e.Backup && !e.PrivateData {
			return fmt.Errorf("%s (%s): backup: is only for an entry with private_data", at, e.Name)
		}
		if t := e.Tick; t != nil {
			if !ValidPluginToolName(t.Tool) {
				return fmt.Errorf("%s (%s): tick: tool %q is not a valid tool name", at, e.Name, t.Tool)
			}
			if t.EverySeconds < PluginMinTickSeconds || t.EverySeconds > PluginMaxTickSeconds {
				return fmt.Errorf("%s (%s): tick: every_seconds must be between %d and %d", at, e.Name, PluginMinTickSeconds, PluginMaxTickSeconds)
			}
		}
		if err := e.validateMembers(); err != nil {
			return fmt.Errorf("%s (%s): %v", at, e.Name, err)
		}
		for k := range e.Env {
			if k == "CONDUIT_PLUGIN_DATA" {
				return fmt.Errorf("%s (%s): env: CONDUIT_PLUGIN_DATA is set by the gateway (see private_data)", at, e.Name)
			}
			if !pluginEnvNameRe.MatchString(k) {
				return fmt.Errorf("%s (%s): env: %q is not a valid variable name", at, e.Name, k)
			}
		}
	}
	return nil
}

// validPluginPost checks an entry's `ingest`, `query` or `device_tools`
// setting (key): the tool is one the entry registers and max_bytes is
// within the bound the endpoints share.
func validPluginPost(at string, e PluginEntry, key, tool string, maxBytes int) error {
	if err := e.checkToolRef(tool); err != nil {
		return fmt.Errorf("%s (%s): %s: %v", at, e.Name, key, err)
	}
	if maxBytes < 0 || maxBytes > PluginIngestMaxBytes {
		return fmt.Errorf("%s (%s): %s: max_bytes must be between 1 and %d", at, e.Name, key, PluginIngestMaxBytes)
	}
	return nil
}

// checkToolRef checks a tool another setting of the entry names: a valid
// name, and one the entry registers.
func (e PluginEntry) checkToolRef(tool string) error {
	if !ValidPluginToolName(tool) {
		return fmt.Errorf("tool %q is not a valid tool name", tool)
	}
	if len(e.Tools) == 0 {
		return nil
	}
	for _, t := range e.Tools {
		if t == tool {
			return nil
		}
	}
	return fmt.Errorf("tool %q is not in the entry's tools", tool)
}

// BackupDataNames lists the plugins whose private directory a backup
// keeps: entries with both `private_data` and `backup`. A disabled entry
// counts: its directory is still there.
func (c *PluginsConfig) BackupDataNames() []string {
	var out []string
	for _, e := range c.Entries {
		if e.PrivateData && e.Backup {
			out = append(out, e.Name)
		}
	}
	return out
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

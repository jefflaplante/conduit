package plugins

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"conduit/internal/config"
	"conduit/internal/principal"
	"conduit/internal/tools/types"
)

// Members' plugins (docs/plugins.md, "Household members"). An entry whose
// `members` is "own" runs once per member: the same program, with a private
// directory of its own and none of the owner's env, args or dir. One whose
// `members` is "shared" answers members from the owner's instance, for the
// tools in `member_tools` only.
//
// What a member's plugins may read of each other (peers.go) stays inside a
// set made for that member: their own instances and the shared ones. A
// shared plugin reads only other shared ones for them, because what it is
// given goes into the owner's instance. The owner's plugins are never in
// such a set.

// MemberDataRoot is the directory that holds the private directories of
// member's own plugin instances, below the members tree that the agent's
// file tools refuse.
func MemberDataRoot(dataRoot, member string) string {
	return filepath.Join(dataRoot, "members", member, config.PluginDataDirName)
}

// memberTempDir is an instance's TMPDIR: beside the private directories
// (no plugin can be called ".tmp"), so no backup keeps it.
func memberTempDir(dataRoot, member, plugin string) string {
	return filepath.Join(MemberDataRoot(dataRoot, member), ".tmp", plugin)
}

// MemberDirs are the directories of member's own instance of plugin: its
// private directory and its temporary one.
func MemberDirs(dataRoot, member, plugin string) []string {
	return []string{filepath.Join(MemberDataRoot(dataRoot, member), plugin), memberTempDir(dataRoot, member, plugin)}
}

// memberEntry is what of the owner's entry applies to a member's own
// instance. It names every setting it takes: one added to the entry later
// does not reach members until it is named here.
func memberEntry(e config.PluginEntry) config.PluginEntry {
	m := config.PluginEntry{
		Name: e.Name, Path: e.Path, Args: e.MemberArgs, Env: e.MemberEnv,
		TimeoutSeconds: e.TimeoutSeconds, Tools: e.Tools, PrivateData: true,
		Tick: e.Tick, Reads: e.Reads,
		Members: e.Members, MemberTools: e.MemberTools, MemberConsent: e.MemberConsent,
	}
	// What the member's own devices may send and ask: the entry's, held to
	// member_tools like everything else of theirs.
	allows := func(tool string) bool {
		return tool != config.PluginPathsTool && (len(e.MemberTools) == 0 || contains(e.MemberTools, tool))
	}
	if e.Ingest != nil && allows(e.Ingest.Tool) {
		m.Ingest = e.Ingest
	}
	if e.Query != nil && allows(e.Query.Tool) {
		m.Query = e.Query
	}
	for _, t := range e.DeviceTools {
		if allows(t) {
			m.DeviceTools = append(m.DeviceTools, t)
		}
	}
	return m
}

// MemberDevice is the owner's plugin p as a member's devices would find
// their own instance of it: to tell which tools those may call without
// starting anything. It is never called itself.
func MemberDevice(p *Plugin) *Plugin {
	return &Plugin{Entry: memberEntry(p.Entry), Manifest: p.Manifest, member: "m_"}
}

// TapTool is the tool of that name a tile of p may call: one the entry
// registers and, on a member's instance, member_tools leaves them.
func (p *Plugin) TapTool(name string) (Tool, bool) {
	if p.member != "" && (name == config.PluginPathsTool || len(p.Entry.MemberTools) > 0 && !contains(p.Entry.MemberTools, name)) {
		return Tool{}, false
	}
	return p.EnabledTool(name)
}

// TakesDevices reports whether p's entry has something for a device to
// call: an ingest, a query or a device tool the plugin offers.
func (p *Plugin) TakesDevices() bool {
	if _, ok := p.IngestTool(); ok {
		return true
	}
	if _, ok := p.QueryTool(); ok {
		return true
	}
	for _, t := range p.Entry.DeviceTools {
		if _, ok := p.DeviceTool(t); ok {
			return true
		}
	}
	return false
}

// NewMember returns the unloaded instance of entry that is member's own.
// It shares prev's call gate when prev is the instance it replaces.
func NewMember(entry config.PluginEntry, dataRoot, member string, prev *Plugin) *Plugin {
	p := New(memberEntry(entry), dataRoot)
	p.member, p.r.member = member, member
	if prev != nil {
		p.gate = prev.gate
	}
	return p
}

// Member is whose own instance p is, "" for the owner's.
func (p *Plugin) Member() string { return p.member }

// sharedFace is the owner's plugin p as members reach it: the same
// instance, only the entry's member_tools, and peers of its own.
func sharedFace(p *Plugin) *Plugin {
	e := p.Entry
	e.Tools = e.MemberTools
	return &Plugin{Entry: e, Manifest: p.Manifest, r: p.r, gate: p.gate, behind: p}
}

// MemberSet is one member's plugins.
type MemberSet struct {
	Member string
	// Plugins are the ones that loaded: own instances and shared faces.
	Plugins []*Plugin
	// Failed names the own instances that did not load.
	Failed []string
}

// LoadMember loads own (made by NewMember for one member) and joins them
// with the owner's shared plugins into the member's set. enter bounds each
// manifest run like a call.
func LoadMember(member string, own, shared []*Plugin, load func(*Plugin) error, logger *slog.Logger) *MemberSet {
	set := &MemberSet{Member: member}
	errs := make([]error, len(own))
	var wg sync.WaitGroup
	for i, p := range own {
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = load(p) }()
	}
	wg.Wait()
	for i, p := range own {
		if errs[i] != nil {
			set.Failed = append(set.Failed, p.Name())
			logger.Warn("member's plugin not loaded", "component", "plugins", "principal", member, "plugin", p.Name(), "error", LogReason(errs[i]))
			continue
		}
		set.Plugins = append(set.Plugins, p)
	}
	var faces []*Plugin
	for _, p := range shared {
		if p.Loaded() {
			faces = append(faces, sharedFace(p))
		}
	}
	set.Plugins = append(set.Plugins, faces...)
	joinPeers(faces) // what a shared plugin may read: shared ones
	all := newPeerSet(set.Plugins)
	for _, p := range set.Plugins {
		if p.member != "" {
			p.peers = all
		}
	}
	return set
}

// LogReason is err for the log without what the plugin wrote to stderr,
// which may quote a member's records.
func LogReason(err error) string {
	var pe *Error
	if errors.As(err, &pe) {
		return fmt.Sprintf("plugin %s %s: %s", pe.Plugin, pe.Verb, pe.Msg)
	}
	return err.Error()
}

// MemberTools are the tools the member may call on p, one of their set.
func (p *Plugin) MemberTools() []Tool {
	var out []Tool
	for _, t := range p.EnabledTools() {
		switch {
		case t.Name == config.PluginPathsTool:
			continue // where files are on the server
		case p.isSignIn(t.Name):
			continue // theirs to send, not the agent's (signin.go)
		case len(p.Entry.MemberTools) > 0 && !contains(p.Entry.MemberTools, t.Name):
			continue
		case originAllowed(t.Origins, OriginAgent):
		case p.member != "" && t.ownerOrigin() != "" && t.forAgent():
			// The person's own to use: they approve each call.
		default:
			continue
		}
		out = append(out, t)
	}
	return out
}

// MemberEnter admits one call of a member's tool, at the moment it runs:
// it checks again that the member may call name now and returns the plugin
// to run it on, the context it runs under (ended when the member loses the
// plugin) and the release of its slot.
type MemberEnter func(ctx context.Context, name string) (*Plugin, context.Context, func(), error)

// ErrMemberPlugin is what a MemberEnter returns when the member may not
// use the plugin (any more).
var ErrMemberPlugin = errors.New("not available in this conversation")

// Tools returns the set's tools for the model, each bound to the member.
func (s *MemberSet) Tools(enter MemberEnter) []*PluginTool {
	var out []*PluginTool
	for _, p := range s.Plugins {
		for _, t := range p.MemberTools() {
			out = append(out, &PluginTool{plugin: p, tool: t, member: s.Member, enter: enter})
		}
	}
	return out
}

// Guide is the prompt's guide to the set's plugins, "" without tools.
func (s *MemberSet) Guide() string {
	var b strings.Builder
	for _, p := range s.Plugins {
		ts := p.MemberTools()
		if len(ts) == 0 {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		whose := "this member's own copy, with only their data"
		if p.member == "" {
			whose = "shared by the owner; read the guide for these tools only"
		}
		names := make([]string, len(ts))
		for i, t := range ts {
			names[i] = ToolName(p.Name(), t.Name)
		}
		fmt.Fprintf(&b, "### %s (%s)\nTools: %s\n%s", p.Name(), whose, strings.Join(names, ", "), strings.TrimSpace(p.Manifest.Description))
		if g := strings.TrimSpace(p.Manifest.Guide); g != "" {
			b.WriteString("\n\n" + g)
		}
	}
	return b.String()
}

// executeForMember is Execute for a member's tool. Nothing of the server
// reaches the member in an answer: a protocol failure is told in general
// words (its reason is logged), and the plugin's own words lose the paths
// of the data and home directories.
func (t *PluginTool) executeForMember(ctx context.Context, args map[string]interface{}) *types.ToolResult {
	if p, _ := principal.From(ctx); p.ID != t.member {
		return memberRefusal(t.Name())
	}
	cc := callContext(ctx)
	if cc.Origin == OriginAgent {
		if as := t.tool.ownerOrigin(); as != "" {
			return t.requestOwnerApproval(ctx, args, as)
		}
	}
	return t.run(ctx, args, cc)
}

// ExecuteApproved asks the member before a call the tool policy says to
// ask about, and runs it with these arguments once they agree.
func (t *PluginTool) ExecuteApproved(ctx context.Context, args map[string]interface{}) *types.ToolResult {
	as := t.tool.ownerOrigin()
	if as == "" {
		as = OriginAgent
	}
	return t.requestOwnerApproval(ctx, args, as)
}

func memberRefusal(name string) *types.ToolResult {
	return types.NewErrorResult("tool_disabled", fmt.Sprintf("tool '%s' is not available in this conversation", name))
}

// runForMember admits the call and runs it.
func (t *PluginTool) runForMember(ctx context.Context, args map[string]interface{}, cc CallContext) *types.ToolResult {
	p, rctx, release, err := t.enter(ctx, t.Name())
	if err != nil {
		if errors.Is(err, ErrMemberPlugin) {
			return memberRefusal(t.Name())
		}
		return &types.ToolResult{Success: false, Error: "The " + t.plugin.Name() + " plugin is busy. Try again in a moment."}
	}
	defer release()
	cc.Principal = t.member
	res, err := p.Call(rctx, t.tool.Name, args, cc)
	if err != nil {
		slog.Warn("member's plugin call failed", "component", "plugins", "principal", t.member,
			"plugin", p.Name(), "tool", t.tool.Name, "error", LogReason(err))
		msg := "The " + p.Name() + " plugin could not answer."
		switch {
		case rctx.Err() != nil && ctx.Err() == nil:
			msg = "The " + p.Name() + " plugin was stopped."
		case TimedOut(err):
			msg = "The " + p.Name() + " plugin took too long to answer."
		}
		return &types.ToolResult{Success: false, Error: msg, Untrusted: true}
	}
	res.Content, res.Error = p.hidePaths(res.Content), p.hidePaths(res.Error)
	out := t.result(res)
	out.Untrusted = true
	return out
}

// HidePaths is s without the server's directories.
func (p *Plugin) HidePaths(s string) string { return p.hidePaths(s) }

// hidePaths takes the server's directories out of a plugin's words.
func (p *Plugin) hidePaths(s string) string {
	dirs := []string{p.r.dataDir, p.dataRoot}
	if p.behind != nil {
		dirs = append(dirs, p.behind.dataRoot)
	}
	if home, err := os.UserHomeDir(); err == nil && len(home) > 1 {
		dirs = append(dirs, home)
	}
	for _, d := range dirs {
		if len(d) > 1 {
			s = strings.ReplaceAll(s, d, "…")
		}
	}
	return s
}

// On is the plugin the tool belongs to.
func (t *PluginTool) On() *Plugin { return t.plugin }

// NewMemberFace is the owner's plugin p with the tools a member would
// have, to count them. It is never called.
func NewMemberFace(p *Plugin) *Plugin {
	f := sharedFace(p)
	if p.Entry.MemberMode() == config.PluginMembersOwn {
		f.Entry.Tools, f.member = p.Entry.Tools, "m_"
	}
	return f
}

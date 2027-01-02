package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"conduit/internal/config"
	"conduit/internal/principal"
)

// ManifestTimeout bounds `manifest` at load, whatever the entry's timeout.
const ManifestTimeout = 10 * time.Second

// Plugin is one configured plugin and, once loaded, its manifest.
type Plugin struct {
	Entry config.PluginEntry
	// Manifest is nil when the plugin did not load.
	Manifest *Manifest
	// Err says why the plugin did not load.
	Err error
	r   runner
	// gate is shared by every Plugin built for the same entry name across
	// reloads (Reload), so a write call on the plugin the gateway had
	// before a reload and one on its replacement still run one at a time,
	// and Busy counts the calls of both.
	gate *callGate
	// private and dataRoot describe an entry with private_data; the
	// directory is made when the manifest is loaded.
	private  bool
	dataRoot string
	// onChanged is told the views a successful call reports changed.
	onChanged atomic.Pointer[func(plugin string, views []string)]
	// onNextTick is told when a successful call asks for the next timer
	// round (CallResult.NextTickSeconds).
	onNextTick atomic.Pointer[func(plugin string, seconds float64)]
	// peers is the set the plugin was loaded with, for its needs; nil for
	// one loaded alone, whose needs then come back not_found.
	peers *peerSet
	// member is whose own instance this is ("" = the owner's), and
	// behind the owner's instance a member's restricted face of it stands
	// for (member.go).
	member string
	behind *Plugin

	failure atomic.Pointer[Failure]
	// program is the executable as it was when the manifest was read.
	program Program
}

// callGate admits one write call at a time (see Call) and counts the
// calls in flight (see Busy).
type callGate struct {
	writing chan struct{}
	running atomic.Int32
}

func newCallGate() *callGate { return &callGate{writing: make(chan struct{}, 1)} }

// OnNextTick sets the function told, after each successful call whose
// result carries next_tick_seconds above 0, how soon the plugin wants its
// timer to fire (the gateway's timer reschedules itself). It must not
// block.
func (p *Plugin) OnNextTick(fn func(plugin string, seconds float64)) {
	p.onNextTick.Store(&fn)
}

// OnChanged sets the function told, after each successful call that
// reports `changed`, which of the plugin's declared views it changed (the
// gateway redraws their tiles). It must not block.
func (p *Plugin) OnChanged(fn func(plugin string, views []string)) {
	p.onChanged.Store(&fn)
}

// HasView reports whether the manifest declares view name.
func (p *Plugin) HasView(name string) bool {
	if p.Manifest == nil {
		return false
	}
	for _, v := range p.Manifest.Views {
		if v.Name == name {
			return true
		}
	}
	return false
}

// SheetView reports whether name is a view the manifest marks as a sheet.
func (p *Plugin) SheetView(name string) bool {
	if p.Manifest == nil {
		return false
	}
	for _, v := range p.Manifest.Views {
		if v.Name == name {
			return v.Sheet
		}
	}
	return false
}

// EnabledTool returns the manifest's tool name when the entry registers it.
func (p *Plugin) EnabledTool(name string) (Tool, bool) {
	for _, t := range p.EnabledTools() {
		if t.Name == name {
			return t, true
		}
	}
	return Tool{}, false
}

// New returns an unloaded plugin for entry. dataRoot is the gateway's data
// directory, where an entry with private_data gets its own directory; ""
// for a caller that has none (such a plugin then does not load).
func New(entry config.PluginEntry, dataRoot string) *Plugin {
	p := &Plugin{Entry: entry, r: runner{entry: entry}, gate: newCallGate()}
	if entry.PrivateData {
		p.dataRoot = dataRoot
		p.private = true
	}
	return p
}

// PrivateDataRoot is the directory that holds every plugin's private
// directory: <dataRoot>/plugin-data.
func PrivateDataRoot(dataRoot string) string {
	return filepath.Join(dataRoot, config.PluginDataDirName)
}

// PrivateDir is the plugin's private directory, or "" when its entry does
// not set private_data.
func (p *Plugin) PrivateDir() string { return p.r.dataDir }

// privateDirs is the plugin's private directory and the directories above
// it that are its to make, outermost first; the last is the plugin's own.
func (p *Plugin) privateDirs() []string {
	if p.member != "" {
		root := MemberDataRoot(p.dataRoot, p.member)
		return []string{filepath.Dir(root), root, filepath.Join(root, p.Entry.Name)}
	}
	root := PrivateDataRoot(p.dataRoot)
	return []string{root, filepath.Join(root, p.Entry.Name)}
}

// preparePrivateDir makes the private directory of an entry with
// private_data, <dataRoot>/plugin-data/<name> (for a member's instance
// <dataRoot>/members/<id>/plugin-data/<name>), owner-only like the ones
// above it. An existing directory that others may enter is tightened; a
// symlink is refused.
func (p *Plugin) preparePrivateDir() error {
	if !p.private {
		return nil
	}
	if p.dataRoot == "" {
		return fmt.Errorf("private_data needs the gateway's data directory, which is not known")
	}
	dirs := p.privateDirs()
	if err := os.MkdirAll(filepath.Dir(dirs[0]), 0o700); err != nil {
		return fmt.Errorf("private_data: %w", err)
	}
	for _, d := range dirs {
		if err := makePrivateDir(d); err != nil {
			return err
		}
	}
	if p.member != "" {
		p.r.tmpDir = memberTempDir(p.dataRoot, p.member, p.Entry.Name)
		for _, d := range []string{filepath.Dir(p.r.tmpDir), p.r.tmpDir} {
			if err := makePrivateDir(d); err != nil {
				return err
			}
		}
	}
	p.r.dataDir = dirs[len(dirs)-1]
	return nil
}

func makePrivateDir(d string) error {
	if err := os.Mkdir(d, 0o700); err != nil && !os.IsExist(err) {
		return fmt.Errorf("private_data: %w", err)
	}
	fi, err := os.Lstat(d)
	if err != nil {
		return fmt.Errorf("private_data: %w", err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("private_data: %s is not a directory", d)
	}
	if fi.Mode().Perm() != 0o700 {
		if err := os.Chmod(d, 0o700); err != nil {
			return fmt.Errorf("private_data: %w", err)
		}
	}
	return nil
}

// DeviceTool is the tool of that name when the entry lists it in
// `device_tools`: one the owner's devices may call (the call endpoint).
func (p *Plugin) DeviceTool(name string) (Tool, bool) {
	for _, t := range p.Entry.DeviceTools {
		if t == name {
			return p.EnabledTool(name)
		}
	}
	return Tool{}, false
}

// IngestTool is the tool the entry's ingest endpoint calls, when the entry
// has one and registers the tool.
func (p *Plugin) IngestTool() (Tool, bool) {
	if p.Entry.Ingest == nil {
		return Tool{}, false
	}
	return p.EnabledTool(p.Entry.Ingest.Tool)
}

// QueryTool is the tool the entry's query endpoint calls, when the entry
// has one and registers the tool. A loaded plugin's query tool is a read
// tool (checkQuery).
func (p *Plugin) QueryTool() (Tool, bool) {
	if p.Entry.Query == nil {
		return Tool{}, false
	}
	return p.EnabledTool(p.Entry.Query.Tool)
}

// manifestTool is the manifest's declaration of tool.
func (p *Plugin) manifestTool(tool string) (Tool, bool) {
	if p.Manifest != nil {
		for _, t := range p.Manifest.Tools {
			if t.Name == tool {
				return t, true
			}
		}
	}
	return Tool{}, false
}

// writes reports whether tool changes state: declared "write", or not
// declared at all (the plugin answers for an unknown tool itself).
func (p *Plugin) writes(tool string) bool {
	if p.Manifest != nil {
		for _, t := range p.Manifest.Tools {
			if t.Name == tool {
				return t.Effect != "read"
			}
		}
	}
	return true
}

// Name is the plugin's configured name.
func (p *Plugin) Name() string { return p.Entry.Name }

// Loaded reports whether the manifest was read and accepted.
func (p *Plugin) Loaded() bool { return p.Manifest != nil }

func (p *Plugin) timeout() time.Duration {
	return time.Duration(p.Entry.Timeout()) * time.Second
}

// LoadManifest runs `manifest` and checks the result. It also applies the
// entry's tools list: a name there the manifest does not declare fails.
func (p *Plugin) LoadManifest(ctx context.Context) error {
	p.Manifest, p.Err = nil, nil
	// Before the run: a file replaced meanwhile differs from this.
	p.program = programAt(p.r.entry.Path)
	if err := p.preparePrivateDir(); err != nil {
		p.Err = err
		return err
	}
	t := p.timeout()
	if t > ManifestTimeout {
		t = ManifestTimeout
	}
	out, err := p.r.run(ctx, t, nil, MaxManifestBytes, "manifest")
	if err == nil {
		var m *Manifest
		if m, err = ParseManifest(p.Entry.Name, out); err == nil {
			if err = p.checkToolFilter(m); err == nil {
				err = p.checkIngest(m)
			}
			if err == nil {
				err = p.checkQuery(m)
			}
			if err == nil {
				err = p.checkDeviceTools(m)
			}
			if err == nil {
				p.Manifest = m
			}
		}
	}
	if err != nil {
		p.Err = err
	}
	return err
}

func (p *Plugin) checkToolFilter(m *Manifest) error {
	if p.member != "" {
		// The owner's instance declares them all or did not load. A
		// member's may leave out one that is not for a member.
		return nil
	}
	for _, want := range p.Entry.Tools {
		found := false
		for _, t := range m.Tools {
			found = found || t.Name == want
		}
		if !found {
			return fmt.Errorf("config tools names %q, which the plugin does not declare", want)
		}
	}
	return nil
}

// checkIngest refuses an ingest setting that names a tool the manifest
// does not declare, or one whose origins leave out devices.
func (p *Plugin) checkIngest(m *Manifest) error {
	if p.Entry.Ingest == nil {
		return nil
	}
	for _, t := range m.Tools {
		if t.Name == p.Entry.Ingest.Tool {
			if !originAllowed(t.Origins, OriginDevice) {
				return fmt.Errorf("config ingest names the tool %q, whose origins do not include %q", t.Name, OriginDevice)
			}
			return nil
		}
	}
	return fmt.Errorf("config ingest names the tool %q, which the plugin does not declare", p.Entry.Ingest.Tool)
}

// checkQuery refuses a query setting that names a tool the manifest does
// not declare, or declares as anything but a read: the query endpoint runs
// its tool with no policy check, which only a read tool may have.
func (p *Plugin) checkQuery(m *Manifest) error {
	if p.Entry.Query == nil {
		return nil
	}
	for _, t := range m.Tools {
		if t.Name != p.Entry.Query.Tool {
			continue
		}
		if t.Effect != "read" {
			return fmt.Errorf("config query names the tool %q, which the plugin declares with effect %q: a query tool must be a read tool", t.Name, t.Effect)
		}
		if !originAllowed(t.Origins, OriginDevice) {
			return fmt.Errorf("config query names the tool %q, whose origins do not include %q", t.Name, OriginDevice)
		}
		return nil
	}
	return fmt.Errorf("config query names the tool %q, which the plugin does not declare", p.Entry.Query.Tool)
}

// checkDeviceTools refuses a device_tools setting that names a tool the
// manifest does not declare, or one whose origins leave out devices.
func (p *Plugin) checkDeviceTools(m *Manifest) error {
	for _, want := range p.Entry.DeviceTools {
		declared := false
		for _, t := range m.Tools {
			if t.Name != want {
				continue
			}
			if !originAllowed(t.Origins, OriginDevice) {
				return fmt.Errorf("config device_tools names the tool %q, whose origins do not include %q", want, OriginDevice)
			}
			declared = true
		}
		if !declared {
			return fmt.Errorf("config device_tools names the tool %q, which the plugin does not declare", want)
		}
	}
	return nil
}

// EnabledTools is the manifest's tools the entry registers.
func (p *Plugin) EnabledTools() []Tool {
	if p.Manifest == nil {
		return nil
	}
	if len(p.Entry.Tools) == 0 {
		return p.Manifest.Tools
	}
	var out []Tool
	for _, t := range p.Manifest.Tools {
		for _, want := range p.Entry.Tools {
			if t.Name == want {
				out = append(out, t)
			}
		}
	}
	return out
}

// Load builds a Plugin for every entry and reads the enabled ones'
// manifests in parallel. A plugin that fails to load is kept with Err set
// and logged; it never stops the gateway.
func Load(ctx context.Context, cfg config.PluginsConfig, dataRoot string, logger *slog.Logger) []*Plugin {
	return Reload(ctx, cfg, dataRoot, logger, nil)
}

// Reload is Load for a gateway that already runs plugins (prev): every
// entry gets a new Plugin and its manifest is read again, so an upgraded
// program's new tools and views are seen, but a Plugin whose name was in
// prev shares its call gate with the one it replaces. prev itself is left
// as it is: calls already running on it finish there.
func Reload(ctx context.Context, cfg config.PluginsConfig, dataRoot string, logger *slog.Logger, prev []*Plugin) []*Plugin {
	if logger == nil {
		logger = slog.Default()
	}
	out := make([]*Plugin, len(cfg.Entries))
	var wg sync.WaitGroup
	for i, e := range cfg.Entries {
		out[i] = New(e, dataRoot)
		if old := Find(prev, e.Name); old != nil && old.gate != nil {
			out[i].gate = old.gate
		}
		if e.Disabled {
			continue
		}
		wg.Add(1)
		go func(p *Plugin) {
			defer wg.Done()
			if err := p.LoadManifest(ctx); err != nil {
				logger.Warn("plugin not loaded", "plugin", p.Name(), "error", err)
				return
			}
			logger.Info("plugin loaded", "plugin", p.Name(), "version", p.Manifest.Version,
				"tools", len(p.EnabledTools()), "views", len(p.Manifest.Views))
		}(out[i])
	}
	wg.Wait()
	joinPeers(out)
	for _, p := range out {
		if missing := p.UnreadNeeds(); len(missing) > 0 {
			logger.Info("plugin asks to read other plugins without the owner's consent (plugins.entries[].reads)",
				"plugin", p.Name(), "reads", strings.Join(missing, ", "))
		}
	}
	return out
}

// Busy reports whether a call of the plugin is running or waiting to run.
// The gateway's timer skips a round rather than queue behind one.
func (p *Plugin) Busy() bool { return p.gate.running.Load() > 0 }

// Call runs one of the plugin's tools. A tool failure is a CallResult with
// OK false; an error is a protocol failure (*Error). The whole result
// document is at most MaxResultBytes.
func (p *Plugin) Call(ctx context.Context, tool string, args map[string]any, cc CallContext) (*CallResult, error) {
	return p.call(ctx, tool, args, cc, MaxResultBytes, 0)
}

// CallIngest is Call for the ingest and call endpoints, whose answer is the result's
// `data`: that may be up to MaxIngestDataBytes, with IngestEnvelopeBytes
// more for the rest of the document. A result over either bound is a
// protocol failure like any oversized result; the plugin has run by then.
func (p *Plugin) CallIngest(ctx context.Context, tool string, args map[string]any, cc CallContext) (*CallResult, error) {
	return p.call(ctx, tool, args, cc, MaxIngestDataBytes+IngestEnvelopeBytes, MaxIngestDataBytes)
}

// Failure is a run of the plugin's program that did not end as it should.
type Failure struct {
	At time.Time
	// What was run: "call <tool>" or "view <name>".
	What string
	Err  error
}

// LastFailure is the latest failed run of this instance since it was
// loaded; false = none. A household member's instance has its own.
func (p *Plugin) LastFailure() (Failure, bool) {
	f := p.failure.Load()
	if f == nil {
		return Failure{}, false
	}
	return *f, true
}

// noteFailure keeps err unless the caller gave up.
func (p *Plugin) noteFailure(ctx context.Context, what string, err error) {
	if err != nil && !errors.Is(ctx.Err(), context.Canceled) {
		p.failure.Store(&Failure{At: time.Now(), What: what, Err: err})
	}
}

// call runs a tool with stdout bounded by limit and, when maxData is set,
// the result's data by maxData.
func (p *Plugin) call(ctx context.Context, tool string, args map[string]any, cc CallContext, limit, maxData int) (*CallResult, error) {
	res, err := p.callOnce(ctx, tool, args, cc, limit, maxData)
	p.noteFailure(ctx, "call "+tool, err)
	return res, err
}

func (p *Plugin) callOnce(ctx context.Context, tool string, args map[string]any, cc CallContext, limit, maxData int) (*CallResult, error) {
	// The manifest's origins are enforced here, on every path into the
	// plugin, before it runs; the plugin checks again itself.
	if t, ok := p.manifestTool(tool); ok && !originAllowed(t.Origins, cc.Origin) {
		return &CallResult{OK: false, Error: OriginRefusal(tool, cc.Origin)}, nil
	}
	if cc.Attended == nil {
		attended := attendedFor(cc.Origin, cc.Interactive)
		cc.Attended = &attended
	}
	if cc.forAgent {
		cc.RootOrigin = OriginAgent
	}
	if args == nil {
		args = map[string]any{}
	}
	var peers map[string]Peer
	// Peers are never chained: a read made for another plugin's need runs
	// without its own.
	if t, ok := p.manifestTool(tool); ok && cc.Origin != OriginPlugin {
		peers = p.readPeers(ctx, t.Needs, args, cc)
	}
	req, err := json.Marshal(CallRequest{Protocol: ProtocolVersion, Tool: tool, Args: args, Context: cc, Peers: peers})
	if err != nil {
		return nil, &Error{Plugin: p.Name(), Verb: "call", Msg: "arguments cannot be encoded: " + err.Error()}
	}
	p.gate.running.Add(1)
	defer p.gate.running.Add(-1)
	// A model often calls several tools at once. Write calls to one plugin
	// run one after another, so a plugin that reads, changes and rewrites a
	// file without a lock of its own cannot lose an update; read calls run
	// in parallel. Waiting counts against the caller's context.
	if p.writes(tool) {
		// Whatever the write changed (a switch among them), what other
		// plugins read before it is not given out after it.
		defer p.peers.forget(p.Name())
		if p.behind != nil {
			defer p.behind.peers.forget(p.Name())
		}
		select {
		case p.gate.writing <- struct{}{}:
			defer func() { <-p.gate.writing }()
		case <-ctx.Done():
			return nil, &Error{Plugin: p.Name(), Verb: "call", Msg: "waiting for another write call: " + ctx.Err().Error()}
		}
	}
	out, err := p.r.run(ctx, p.timeout(), req, limit, "call", tool)
	if err != nil {
		return nil, err
	}
	var res CallResult
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, &Error{Plugin: p.Name(), Verb: "call", Msg: "result is not valid JSON: " + err.Error()}
	}
	if maxData > 0 && len(res.Data) > maxData {
		return nil, &Error{Plugin: p.Name(), Verb: "call", Msg: fmt.Sprintf("data is more than %d bytes", maxData), tooLarge: true}
	}
	if !res.OK && strings.TrimSpace(res.Error) == "" {
		res.Error = "the plugin reported a failure without a reason"
	}
	res.Error = clip(res.Error, MaxErrorChars)
	// Only views the manifest declares count as changed.
	var views []string
	for _, v := range res.Changed {
		if p.HasView(v) && !contains(views, v) {
			views = append(views, v)
		}
	}
	res.Changed = views
	// A member's call to a shared plugin is a call to the owner's instance:
	// the owner's tiles and timer hear of it.
	heard := p
	if p.behind != nil {
		heard = p.behind
	}
	if fn := heard.onChanged.Load(); fn != nil && res.OK && len(views) > 0 {
		(*fn)(p.Name(), views)
	}
	if fn := heard.onNextTick.Load(); fn != nil && res.OK && res.NextTickSeconds > 0 {
		(*fn)(p.Name(), res.NextTickSeconds)
	}
	return &res, nil
}

// View runs `view <name>`. The scene is returned as the plugin wrote it;
// the caller validates it before drawing it.
func (p *Plugin) View(ctx context.Context, name string, args map[string]any) (*ViewResult, error) {
	res, err := p.viewOnce(ctx, name, args)
	p.noteFailure(ctx, "view "+name, err)
	return res, err
}

func (p *Plugin) viewOnce(ctx context.Context, name string, args map[string]any) (*ViewResult, error) {
	attended := true
	peers := p.readPeers(ctx, p.viewNeeds(name), args, CallContext{Origin: RootView, Principal: principal.Owner.String(), Attended: &attended})
	req, err := json.Marshal(ViewRequest{Protocol: ProtocolVersion, View: name, Args: args, Peers: peers, Supports: []string{SheetCapability, RichCapability, CompactCapability, BarsCapability, FormsCapability}})
	if err != nil {
		return nil, &Error{Plugin: p.Name(), Verb: "view", Msg: "arguments are not JSON: " + err.Error()}
	}
	out, err := p.r.run(ctx, p.timeout(), req, MaxResultBytes, "view", name)
	if err != nil {
		return nil, err
	}
	var res ViewResult
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, &Error{Plugin: p.Name(), Verb: "view", Msg: "result is not valid JSON: " + err.Error()}
	}
	res.Error = clip(res.Error, MaxErrorChars)
	return &res, nil
}

// Find returns the plugin called name, or nil.
func Find(ps []*Plugin, name string) *Plugin {
	for _, p := range ps {
		if p.Name() == name {
			return p
		}
	}
	return nil
}

// Guides is the agent's guide to the loaded plugins: one subsection per
// plugin with tools, from its manifest. "" when there is none.
func Guides(ps []*Plugin) string {
	var b strings.Builder
	loaded := make([]*Plugin, 0, len(ps))
	for _, p := range ps {
		if p.Loaded() && len(p.EnabledTools()) > 0 {
			loaded = append(loaded, p)
		}
	}
	sort.Slice(loaded, func(i, j int) bool { return loaded[i].Name() < loaded[j].Name() })
	for _, p := range loaded {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		how := ""
		if p.Entry.OnDemand {
			how = ", through " + OnDemandName
		}
		// A guide says what the plugin is; the description stands in for one.
		text := strings.TrimSpace(p.Manifest.Guide)
		if text == "" {
			text = strings.TrimSpace(p.Manifest.Description)
		}
		fmt.Fprintf(&b, "### %s (tools %s_*%s)\n%s", p.Name(), p.Name(), how, text)
	}
	return b.String()
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

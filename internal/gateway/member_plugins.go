package gateway

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"conduit/internal/ai"
	"conduit/internal/config"
	"conduit/internal/members"
	"conduit/internal/plugins"
	"conduit/internal/principal"
	"conduit/internal/tools/types"
)

// Members' plugins (docs/plugins.md, "Household members"): which plugins a
// member has, their own instances, and the processes run for them.
//
// Everything is decided from what is true now: the plugins the gateway
// runs, the members registry (switched on, active, not a guest) and the
// member's own recorded yes. `allowed` answers that, and is asked when a
// turn is admitted, again when a tool is looked up at ExecuteTool, again
// when its process is about to start (enter, also for a call approved
// later), and every second for what is running (sweep). Nothing is started
// before the member's first turn, or the first request of one of their
// devices (member_plugins_device.go); after that their timer keeps going.

const (
	// Processes for members at one time, for one member and for all.
	memberPluginSlotsEach = 2
	memberPluginSlotsAll  = 4
	// memberPluginRetry is how long an instance that did not load is left
	// alone.
	memberPluginRetry = time.Minute
	// memberPluginStopWait bounds the wait for a stopped instance's
	// process before its files are deleted.
	memberPluginStopWait = 15 * time.Second
)

// memberRun is what a member's use of one plugin runs under. Its context
// ends when they lose the plugin.
type memberRun struct {
	member, plugin string
	ctx            context.Context
	cancel         context.CancelFunc
	calls          sync.WaitGroup
	// last is the instance loaded last, whose call gate the next shares.
	last *plugins.Plugin
}

// memberPluginSet is a member's loaded plugins for one key (what they were
// allowed and which plugin set the gateway ran).
type memberPluginSet struct {
	key     string
	from    []*plugins.Plugin
	ready   chan struct{}
	set     *plugins.MemberSet
	tools   map[string]*plugins.PluginTool
	view    ai.MemberPlugins
	retryAt time.Time // zero: everything loaded
}

type memberPlugins struct {
	g *Gateway

	all chan struct{} // slots, all members

	// changes counts what changes members' plugins without the registry:
	// their own answers and plugin reloads (checkClientWire).
	changes atomic.Uint64

	mu       sync.Mutex
	sets     map[string]*memberPluginSet
	runs     map[string]*memberRun
	slots    map[string]chan struct{} // per member
	deleting map[string]bool          // "<member>/<plugin>" whose files are being deleted
	codes    map[string]*memberPluginCode
	timers   map[string]*memberPluginTimer
	closed   bool

	consentMu sync.Mutex // one change of answers at a time

	loop struct {
		sync.Mutex
		cancel context.CancelFunc
		wg     sync.WaitGroup
	}
	// Overridden by tests.
	now       func() time.Time
	tickEvery time.Duration
	floor     time.Duration
	every     time.Duration
}

func newMemberPlugins(g *Gateway) *memberPlugins {
	return &memberPlugins{g: g, all: make(chan struct{}, memberPluginSlotsAll),
		sets: map[string]*memberPluginSet{}, runs: map[string]*memberRun{}, slots: map[string]chan struct{}{},
		deleting: map[string]bool{}, codes: map[string]*memberPluginCode{}, timers: map[string]*memberPluginTimer{},
		now: time.Now, tickEvery: time.Second, floor: pluginTickFloor}
}

func runKey(member, plugin string) string { return member + "/" + plugin }

// memberAccess is what a member has now.
type memberAccess struct {
	own, shared []*plugins.Plugin // the owner's Plugin of each entry
	// waiting are own plugins that need the member's yes first.
	waiting []string
}

func (a memberAccess) has(name string) bool {
	return plugins.Find(a.own, name) != nil || plugins.Find(a.shared, name) != nil
}

func (a memberAccess) key() string {
	var b strings.Builder
	for _, p := range a.own {
		b.WriteString("own:" + p.Name() + " ")
	}
	for _, p := range a.shared {
		b.WriteString("shared:" + p.Name() + " ")
	}
	return b.String()
}

// allowed is what member id may use of the plugin set ps now. An error
// means the member may not act at all.
func (mp *memberPlugins) allowed(id string, ps []*plugins.Plugin) (memberAccess, error) {
	var a memberAccess
	m, err := mp.g.members.Check(id)
	if err != nil {
		return a, err
	}
	on := map[string]bool{}
	for _, n := range m.PluginsOn() {
		on[n] = true
	}
	if len(on) == 0 {
		return a, nil
	}
	var consents map[string]members.PluginConsent
	for _, p := range ps {
		e := p.Entry
		if e.Disabled || !on[e.Name] {
			continue
		}
		switch e.MemberMode() {
		case config.PluginMembersShared:
			if p.Loaded() {
				a.shared = append(a.shared, p)
			}
		case config.PluginMembersOwn:
			if e.MemberConsent {
				if consents == nil {
					// Unreadable answers are no answers.
					if consents, err = mp.g.members.PluginConsents(id); err != nil {
						mp.g.logger.Error("members: plugin answers cannot be read; plugins that need one stay off",
							"component", "plugins", "principal", id, "error", err)
						consents = map[string]members.PluginConsent{}
					}
				}
				if !consents[e.Name].Accepts(pluginNoticeVersion) {
					a.waiting = append(a.waiting, e.Name)
					continue
				}
			}
			mp.mu.Lock()
			gone := mp.deleting[runKey(id, e.Name)]
			mp.mu.Unlock()
			if !gone {
				a.own = append(a.own, p)
			}
		}
	}
	return a, nil
}

// load returns member id's plugins, starting and loading what is new. It
// returns nil when they have none.
func (mp *memberPlugins) load(ctx context.Context, id string) (*memberPluginSet, error) {
	ps := mp.g.pluginList()
	a, err := mp.allowed(id, ps)
	if err != nil {
		return nil, err
	}
	key := a.key()
	mp.mu.Lock()
	if mp.closed {
		mp.mu.Unlock()
		return nil, plugins.ErrMemberPlugin
	}
	cur := mp.sets[id]
	if cur == nil || cur.key != key || !samePlugins(cur.from, ps) || cur.stale(mp.now()) {
		cur = &memberPluginSet{key: key, from: ps, ready: make(chan struct{})}
		mp.sets[id] = cur
		own := make([]*plugins.Plugin, len(a.own))
		root := mp.g.members.DataRoot()
		for i, p := range a.own {
			run := mp.runLocked(id, p.Name())
			own[i] = plugins.NewMember(p.Entry, root, id, run.last)
			run.last = own[i]
			own[i].OnChanged(func(plugin string, views []string) { mp.g.memberViewsChanged(id, plugin, views) })
			mp.watchNextTick(own[i])
		}
		go mp.fill(cur, id, own, a.shared)
	}
	mp.mu.Unlock()
	select {
	case <-cur.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return cur, nil
}

// stale reports a loaded set with a failure whose retry is due.
func (s *memberPluginSet) stale(now time.Time) bool {
	select {
	case <-s.ready:
		return !s.retryAt.IsZero() && !now.Before(s.retryAt)
	default:
		return false
	}
}

func samePlugins(a, b []*plugins.Plugin) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (mp *memberPlugins) fill(s *memberPluginSet, id string, own, shared []*plugins.Plugin) {
	defer close(s.ready)
	s.set = plugins.LoadMember(id, own, shared, func(p *plugins.Plugin) error {
		rctx, release, err := mp.slot(context.Background(), id, p.Name())
		if err != nil {
			return err
		}
		defer release()
		// Loading makes the instance's directory: not for a member who
		// was removed (and perhaps purged) in the meantime.
		if a, err := mp.allowed(id, mp.g.pluginList()); err != nil || !a.has(p.Name()) {
			return plugins.ErrMemberPlugin
		}
		return p.LoadManifest(rctx)
	}, mp.g.logger)
	if len(s.set.Failed) > 0 {
		s.retryAt = mp.now().Add(memberPluginRetry)
	}
	p, err := principal.Member(id)
	if err != nil {
		return
	}
	s.tools = map[string]*plugins.PluginTool{}
	s.view = ai.MemberPlugins{Principal: p, Guide: s.set.Guide()}
	registered := map[string]bool{}
	if mp.g.tools != nil {
		for _, n := range mp.g.tools.PluginToolNames() {
			registered[n] = true
		}
	}
	for _, t := range s.set.Tools(func(ctx context.Context, name string) (*plugins.Plugin, context.Context, func(), error) {
		return mp.enter(ctx, id, name)
	}) {
		if !registered[t.Name()] {
			continue // refused for its name, or not offered by the owner's entry
		}
		if mp.g.tools != nil {
			t.SetToolServices(mp.g.tools.GetServices())
		}
		s.tools[t.Name()] = t
		s.view.Tools = append(s.view.Tools, ai.Tool{Name: t.Name(), Description: t.Description(), Parameters: t.Parameters()})
	}
	sort.Slice(s.view.Tools, func(i, j int) bool { return s.view.Tools[i].Name < s.view.Tools[j].Name })
}

// runLocked is the run of member's plugin, made when there is none. The
// caller holds mp.mu.
func (mp *memberPlugins) runLocked(member, plugin string) *memberRun {
	k := runKey(member, plugin)
	r := mp.runs[k]
	if r == nil {
		r = &memberRun{member: member, plugin: plugin}
		r.ctx, r.cancel = context.WithCancel(context.Background())
		mp.runs[k] = r
	}
	return r
}

// slot takes a process slot for member's plugin: one of theirs, then one
// of everybody's. The context it returns ends with ctx or when the member
// loses the plugin.
func (mp *memberPlugins) slot(ctx context.Context, member, plugin string) (context.Context, func(), error) {
	mp.mu.Lock()
	if mp.closed || mp.deleting[runKey(member, plugin)] {
		mp.mu.Unlock()
		return nil, nil, plugins.ErrMemberPlugin
	}
	run := mp.runLocked(member, plugin)
	run.calls.Add(1)
	each := mp.slots[member]
	if each == nil {
		each = make(chan struct{}, memberPluginSlotsEach)
		mp.slots[member] = each
	}
	mp.mu.Unlock()

	rctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(run.ctx, cancel)
	end := func() { stop(); cancel(); run.calls.Done() }
	select {
	case each <- struct{}{}:
	case <-rctx.Done():
		end()
		return nil, nil, rctx.Err()
	}
	select {
	case mp.all <- struct{}{}:
	case <-rctx.Done():
		<-each
		end()
		return nil, nil, rctx.Err()
	}
	return rctx, func() { <-mp.all; <-each; end() }, nil
}

// enter is the plugins.MemberEnter of member id: the tool must still be
// theirs, from the plugins the gateway runs now.
func (mp *memberPlugins) enter(ctx context.Context, id, name string) (*plugins.Plugin, context.Context, func(), error) {
	s, err := mp.load(ctx, id)
	if err != nil {
		return nil, nil, nil, plugins.ErrMemberPlugin
	}
	t := s.tools[name]
	if t == nil {
		return nil, nil, nil, plugins.ErrMemberPlugin
	}
	rctx, release, err := mp.slot(ctx, id, t.Plugin())
	if err != nil {
		return nil, nil, nil, err
	}
	// Waiting for the slot may have taken a while.
	if a, err := mp.allowed(id, mp.g.pluginList()); err != nil || !a.has(t.Plugin()) {
		release()
		return nil, nil, nil, plugins.ErrMemberPlugin
	}
	return t.On(), rctx, release, nil
}

// forTurn is what p's turn has of plugins.
func (mp *memberPlugins) forTurn(ctx context.Context, p principal.Principal) ai.MemberPlugins {
	out := ai.MemberPlugins{Principal: p}
	if mp == nil || !p.IsMember() {
		return out
	}
	s, err := mp.load(ctx, p.ID)
	if err != nil {
		return out
	}
	if s.set != nil {
		out = s.view
	}
	if a, err := mp.allowed(p.ID, mp.g.pluginList()); err == nil {
		out.Waiting = a.waiting
	}
	return out
}

// MemberPluginTool implements tools.MemberPluginTools.
func (mp *memberPlugins) MemberPluginTool(ctx context.Context, p principal.Principal, name string) (types.Tool, bool) {
	if !p.IsMember() {
		return nil, false
	}
	s, err := mp.load(ctx, p.ID)
	if err != nil {
		return nil, false
	}
	t := s.tools[name]
	if t == nil {
		return nil, false
	}
	return t, true
}

// toolCount is how many plugin tools member id has, going by the owner's
// manifests so that asking starts nothing.
func (mp *memberPlugins) toolCount(id string) int {
	if mp == nil {
		return 0
	}
	a, err := mp.allowed(id, mp.g.pluginList())
	if err != nil {
		return 0
	}
	n := 0
	for _, p := range a.own {
		n += len(plugins.NewMemberFace(p).MemberTools())
	}
	for _, p := range a.shared {
		n += len(plugins.NewMemberFace(p).MemberTools())
	}
	return n
}

// sweep stops what runs for a member who lost the plugin: disabled,
// expired, removed, switched off, taken back, or gone from the config.
func (mp *memberPlugins) sweep() {
	if mp == nil {
		return
	}
	mp.mu.Lock()
	ids := map[string]bool{}
	for _, r := range mp.runs {
		ids[r.member] = true
	}
	for id := range mp.sets {
		ids[id] = true
	}
	mp.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	ps := mp.g.pluginList()
	for id := range ids {
		a, err := mp.allowed(id, ps)
		mp.mu.Lock()
		for k, r := range mp.runs {
			if r.member == id && (err != nil || !a.has(r.plugin)) {
				r.cancel()
				delete(mp.runs, k)
				delete(mp.timers, k)
			}
		}
		if err != nil {
			delete(mp.sets, id)
		}
		mp.mu.Unlock()
	}
}

// deleteData stops member's instance of plugin and deletes its files. It
// reports whether there were any.
func (mp *memberPlugins) deleteData(ctx context.Context, member, plugin string) (bool, error) {
	k := runKey(member, plugin)
	mp.mu.Lock()
	if mp.deleting[k] {
		mp.mu.Unlock()
		return false, errors.New("already being deleted")
	}
	mp.deleting[k] = true
	run := mp.runs[k]
	delete(mp.runs, k)
	delete(mp.timers, k)
	delete(mp.sets, member)
	mp.mu.Unlock()
	defer func() {
		mp.mu.Lock()
		delete(mp.deleting, k)
		delete(mp.sets, member)
		mp.mu.Unlock()
	}()
	if run != nil {
		run.cancel()
		done := make(chan struct{})
		go func() { run.calls.Wait(); close(done) }()
		wctx, cancel := context.WithTimeout(ctx, memberPluginStopWait)
		defer cancel()
		select {
		case <-done:
		case <-wctx.Done():
			return false, errors.New("the plugin did not stop in time")
		}
	}
	if q := mp.g.itemActions.q; q != nil {
		// What they tapped and typed on the plugin's tiles.
		if err := q.forgetPlugin(member, plugin); err != nil {
			return false, fmt.Errorf("delete the taps: %w", err)
		}
	}
	had := false
	for _, dir := range plugins.MemberDirs(mp.g.members.DataRoot(), member, plugin) {
		if _, err := os.Lstat(dir); err == nil {
			had = true
		}
		if err := os.RemoveAll(dir); err != nil {
			return had, fmt.Errorf("delete the files: %w", err)
		}
	}
	return had, nil
}

// close stops everything and waits for it, up to ctx.
func (mp *memberPlugins) close(ctx context.Context) {
	if mp == nil {
		return
	}
	mp.stopTimers(ctx)
	mp.mu.Lock()
	mp.closed = true
	var runs []*memberRun
	for _, r := range mp.runs {
		r.cancel()
		runs = append(runs, r)
	}
	mp.mu.Unlock()
	done := make(chan struct{})
	go func() {
		for _, r := range runs {
			r.calls.Wait()
		}
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		mp.g.logger.Warn("members' plugins did not stop in time", "component", "plugins")
	}
}

// problems counts members' instances that did not load or whose timer
// fails, for the status check: a number, never whose.
func (mp *memberPlugins) problems() int {
	if mp == nil {
		return 0
	}
	mp.mu.Lock()
	defer mp.mu.Unlock()
	bad := map[string]bool{}
	for id, s := range mp.sets {
		select {
		case <-s.ready:
			for _, n := range s.set.Failed {
				bad[runKey(id, n)] = true
			}
		default:
		}
	}
	for k, t := range mp.timers {
		if t.failed {
			bad[k] = true
		}
	}
	return len(bad)
}

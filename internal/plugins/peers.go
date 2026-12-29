package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"conduit/internal/config"
	"conduit/internal/monitoring"
)

// Peer reads (docs/plugins.md, "Reading another plugin"). A tool or a view
// may declare `needs`: reads of other plugins' shared read tools. Before it
// runs the tool or draws the view, the gateway makes those the owner
// consented to (the entry's `reads`), in parallel, and puts the answers in
// the request as `peers`. The protocol stays one-shot.
//
// A read that fails is a code in the answer. It never fails the call or
// the tile.
//
//   - The peer is called with origin "plugin", `via` the reading plugin
//     and `root_origin` the origin of the call being served, whose
//     principal and attended marks are copied. The peer applies what the
//     owner keeps from the agent when the root is the agent.
//   - Peers are not chained: a read never has its own needs read.
//   - An answer is kept for peerCacheTTL and given again to the same
//     question for the same kind of caller, so tiles drawn together ask
//     once. A write call on the peer forgets its answers. A read for the
//     agent is always made afresh: the peer keeps a log of those.
//
// Logs hold names and sizes, never a value.

const (
	// peerTimeout bounds one read.
	peerTimeout = 5 * time.Second
	// peerCacheTTL is how long an answer is given again.
	peerCacheTTL = 30 * time.Second
	// peerCacheMax bounds the kept answers.
	peerCacheMax = 64
)

// peerSet is the plugins loaded together, which may read each other.
type peerSet struct {
	byName map[string]*Plugin
	now    func() time.Time

	mu    sync.Mutex
	cache map[string]peerAnswer
	// gen counts a plugin's write calls; an answer read under an older
	// count is not used.
	gen map[string]int
}

type peerAnswer struct {
	peer  Peer
	gen   int
	until time.Time
}

// joinPeers lets the plugins read each other.
func joinPeers(ps []*Plugin) {
	set := newPeerSet(ps)
	for _, p := range ps {
		p.peers = set
	}
}

func newPeerSet(ps []*Plugin) *peerSet {
	set := &peerSet{byName: map[string]*Plugin{}, now: time.Now, cache: map[string]peerAnswer{}, gen: map[string]int{}}
	for _, p := range ps {
		set.byName[p.Name()] = p
	}
	return set
}

// LoadWithPeers loads the entry called name, disabled or not, and beside
// it the enabled plugins its `reads` name, for the command line. The error
// is why name itself did not load.
func LoadWithPeers(ctx context.Context, cfg config.PluginsConfig, dataRoot, name string) (*Plugin, error) {
	var p *Plugin
	for _, e := range cfg.Entries {
		if e.Name == name {
			p = New(e, dataRoot)
		}
	}
	if p == nil {
		return nil, fmt.Errorf("no plugin %q in the config", name)
	}
	if err := p.LoadManifest(ctx); err != nil {
		return nil, err
	}
	set := []*Plugin{p}
	var wg sync.WaitGroup
	for _, e := range cfg.Entries {
		if e.Disabled || e.Name == name || !readsFrom(p.Entry, e.Name) {
			continue
		}
		peer := New(e, dataRoot)
		set = append(set, peer)
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = peer.LoadManifest(ctx) // a peer that does not load is not_found
		}()
	}
	wg.Wait()
	joinPeers(set)
	return p, nil
}

func readsFrom(e config.PluginEntry, plugin string) bool {
	for _, r := range e.Reads {
		if strings.HasPrefix(r, plugin+".") {
			return true
		}
	}
	return false
}

// Reads lists what the plugin's enabled tools and its views ask of other
// plugins, as "<plugin>.<tool>", sorted.
func (p *Plugin) Reads() []string {
	if p.Manifest == nil {
		return nil
	}
	seen := map[string]bool{}
	for _, t := range p.EnabledTools() {
		for _, n := range t.Needs {
			seen[n.Read()] = true
		}
	}
	for _, v := range p.Manifest.Views {
		for _, n := range v.Needs {
			seen[n.Read()] = true
		}
	}
	out := make([]string, 0, len(seen))
	for r := range seen {
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}

// UnreadNeeds is Reads without what the owner consented to.
func (p *Plugin) UnreadNeeds() []string {
	var out []string
	for _, r := range p.Reads() {
		if plugin, tool, _ := strings.Cut(r, "."); !p.Entry.MayRead(plugin, tool) {
			out = append(out, r)
		}
	}
	return out
}

func (p *Plugin) viewNeeds(name string) []Need {
	if p.Manifest == nil {
		return nil
	}
	for _, v := range p.Manifest.Views {
		if v.Name == name {
			return v.Needs
		}
	}
	return nil
}

// readPeers answers needs for a call of p with args and context cc. It
// returns nil when there are none.
func (p *Plugin) readPeers(ctx context.Context, needs []Need, args map[string]any, cc CallContext) map[string]Peer {
	if len(needs) == 0 {
		return nil
	}
	out := make(map[string]Peer, len(needs))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, n := range needs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			peer := p.readPeer(ctx, n, args, cc)
			mu.Lock()
			out[n.As] = peer
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out
}

func (p *Plugin) readPeer(ctx context.Context, n Need, args map[string]any, cc CallContext) Peer {
	start := time.Now()
	peer, outcome := p.askPeer(ctx, n, args, cc)
	monitoring.Perf().PluginPeer.At(outcome).Inc()
	level := slog.LevelDebug
	switch outcome {
	case monitoring.PeerTimeout, monitoring.PeerTooLarge, monitoring.PeerFailed:
		level = slog.LevelWarn
	}
	slog.Log(ctx, level, "plugin peer read", "component", "plugins", "plugin", p.Name(), "reads", n.Read(),
		"root", cc.root(), "result", monitoring.PeerOutcomeLabel.Values[outcome], "bytes", len(peer.Data),
		"duration_ms", time.Since(start).Milliseconds())
	return peer
}

func (p *Plugin) askPeer(ctx context.Context, n Need, args map[string]any, cc CallContext) (Peer, int) {
	if !p.Entry.MayRead(n.Plugin, n.Tool) {
		return Peer{Code: PeerNotAllowed}, monitoring.PeerNotAllowed
	}
	if p.peers == nil {
		return Peer{Code: PeerNotFound}, monitoring.PeerNotFound
	}
	callee := p.peers.byName[n.Plugin]
	if callee == nil || !callee.Loaded() {
		return Peer{Code: PeerNotFound}, monitoring.PeerNotFound
	}
	t, ok := callee.manifestTool(n.Tool)
	if !ok {
		return Peer{Code: PeerNotFound}, monitoring.PeerNotFound
	}
	if _, enabled := callee.EnabledTool(n.Tool); !enabled || !t.Share || t.Effect != "read" {
		return Peer{Code: PeerNotAllowed}, monitoring.PeerNotAllowed
	}

	pc := CallContext{Origin: OriginPlugin, Principal: cc.Principal, Client: cc.Client,
		Interactive: cc.Interactive, Attended: cc.Attended, Via: p.Name(), RootOrigin: cc.root()}
	filled := fillNeedArgs(n, args)
	key, gen, cacheable := "", 0, false
	if pc.RootOrigin != OriginAgent {
		if raw, err := json.Marshal([]any{n.Plugin, n.Tool, filled, pc.RootOrigin, pc.Principal, pc.Attended}); err == nil {
			key, cacheable = string(raw), true
			var hit bool
			var kept Peer
			if kept, gen, hit = p.peers.lookup(n.Plugin, key); hit {
				return kept, monitoring.PeerCached
			}
		}
	}

	rctx, cancel := context.WithTimeout(ctx, peerTimeout)
	defer cancel()
	res, err := callee.call(rctx, n.Tool, filled, pc, MaxPeerBytes+IngestEnvelopeBytes, MaxPeerBytes)
	var peer Peer
	outcome := monitoring.PeerOK
	var pe *Error
	switch {
	case err == nil && res.OK:
		peer = Peer{OK: true, Data: res.Data}
	case err == nil:
		// The peer answered, and said no.
		peer, outcome = Peer{Code: PeerNotAllowed}, monitoring.PeerNotAllowed
	case errors.As(err, &pe) && pe.tooLarge:
		peer, outcome = Peer{Code: PeerTooLarge}, monitoring.PeerTooLarge
	case errors.As(err, &pe) && pe.timedOut:
		peer, outcome = Peer{Code: PeerTimeout}, monitoring.PeerTimeout
	default:
		peer, outcome = Peer{Code: PeerFailed}, monitoring.PeerFailed
	}
	// A failure is kept too: one slow peer then costs the tiles drawn
	// together one timeout, not one each. A call the caller gave up on
	// says nothing about the peer.
	if cacheable && ctx.Err() == nil {
		p.peers.keep(key, gen, peer)
	}
	return peer, outcome
}

func (s *peerSet) lookup(plugin, key string) (Peer, int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	gen := s.gen[plugin]
	a, ok := s.cache[key]
	if !ok || a.gen != gen || !s.now().Before(a.until) {
		return Peer{}, gen, false
	}
	return a.peer, gen, true
}

// keep stores an answer read when the peer's count of writes was gen.
func (s *peerSet) keep(key string, gen int, peer Peer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if len(s.cache) >= peerCacheMax {
		for k, a := range s.cache {
			if !now.Before(a.until) {
				delete(s.cache, k)
			}
		}
		if len(s.cache) >= peerCacheMax {
			return
		}
	}
	s.cache[key] = peerAnswer{peer: peer, gen: gen, until: now.Add(peerCacheTTL)}
}

// forget drops what other plugins read from plugin. s may be nil.
func (s *peerSet) forget(plugin string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gen[plugin]++
}

// needArgRe is a whole-value template of a need's argument.
var needArgRe = regexp.MustCompile(`^\{\{args\.([a-z][a-z0-9_]{0,31})\}\}$`)

// fillNeedArgs is the need's arguments with the caller's in place of their
// templates; a template whose argument was not given is left out.
func fillNeedArgs(n Need, args map[string]any) map[string]any {
	out := make(map[string]any, len(n.Args))
	for k, v := range n.Args {
		if s, ok := v.(string); ok {
			if m := needArgRe.FindStringSubmatch(s); m != nil {
				if got, ok := args[m[1]]; ok {
					out[k] = got
				}
				continue
			}
		}
		out[k] = v
	}
	return out
}

// checkNeeds checks what a tool or a view of the plugin self asks of
// other plugins. The plugins named need not exist: a need of one that is
// not there comes back not_found.
func checkNeeds(self string, needs []Need) error {
	if len(needs) > MaxNeeds {
		return fmt.Errorf("needs more than %d reads", MaxNeeds)
	}
	seen := map[string]bool{}
	for _, n := range needs {
		if !config.ValidPluginToolName(n.As) || seen[n.As] {
			return fmt.Errorf("need %q: invalid or repeated name", n.As)
		}
		seen[n.As] = true
		if !config.ValidPluginName(n.Plugin) || !config.ValidPluginToolName(n.Tool) {
			return fmt.Errorf("need %s: %q is not a plugin's tool", n.As, n.Read())
		}
		if n.Plugin == self {
			return fmt.Errorf("need %s: reads the plugin itself", n.As)
		}
		for k, v := range n.Args {
			if err := checkNeedArg(v, true); err != nil {
				return fmt.Errorf("need %s: argument %s: %w", n.As, k, err)
			}
		}
		b, err := json.Marshal(n.Args)
		if err != nil {
			return err
		}
		if len(b) > MaxSchemaBytes {
			return fmt.Errorf("need %s: args are larger than %d bytes", n.As, MaxSchemaBytes)
		}
	}
	return nil
}

// checkNeedArg refuses a template that would not be filled in: one that is
// not the whole value of an argument.
func checkNeedArg(v any, top bool) error {
	switch v := v.(type) {
	case string:
		if strings.Contains(v, "{{") && (!top || !needArgRe.MatchString(v)) {
			return fmt.Errorf("%q: a template is the whole value of an argument, {{args.<name>}}", v)
		}
	case []any:
		for _, x := range v {
			if err := checkNeedArg(x, false); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, x := range v {
			if err := checkNeedArg(x, false); err != nil {
				return err
			}
		}
	}
	return nil
}

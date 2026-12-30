package gateway

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"conduit/internal/activity"
	"conduit/internal/ai"
	"conduit/internal/channels"
	"conduit/internal/datadir"
	"conduit/internal/hoststat"
	"conduit/internal/maintenance"
	"conduit/internal/tools/approvalgate"
	"conduit/internal/top"
	"conduit/internal/version"
)

// The gateway's side of `conduit top` (docs/top.md): the collector and what
// only the gateway knows. Reads and stops come in over the control socket
// (control_socket.go), GET /api/top and POST /api/top/stop (top_api.go),
// the SSH terminal (direct_client.go) and the Aegis plugin, which uses the
// socket.

type topService struct {
	once sync.Once
	c    *top.Collector
	wg   sync.WaitGroup

	mu         sync.Mutex
	names      map[string]cachedName
	services   []top.Service
	servicesAt time.Time
	refreshing bool

	// editMu lets one change of a core file, provider or alias in at a time.
	editMu sync.Mutex
	aiSeen aiParsed // guarded by editMu
}

type cachedName struct {
	name string
	at   time.Time
}

const (
	// topNameTTL is how long a session's name is kept before it is read
	// again: a rename shows within it.
	topNameTTL = 15 * time.Second
	// topServicesTTL spaces the health checks.
	topServicesTTL = 5 * time.Second
)

// top returns the collector.
func (g *Gateway) top() *top.Collector {
	s := &g.topSvc
	s.once.Do(func() {
		disk := ""
		if g.config != nil {
			if dd, err := datadir.New(g.config.DataDir); err == nil {
				disk = dd.Root()
			}
		}
		s.names = map[string]cachedName{}
		s.c = top.New(top.Options{
			Version: version.Version, DiskPath: disk,
			Fill: g.fillTop, Databases: g.topDatabases, Servers: g.topServers,
			Redact: approvalgate.RedactCommand,
		})
	})
	return s.c
}

// startTop runs the sampler for the gateway's life.
func (g *Gateway) startTop(ctx context.Context) {
	c := g.top()
	g.topSvc.wg.Add(1)
	go func() {
		defer g.topSvc.wg.Done()
		c.Run(ctx)
	}()
	g.startTopSensors(ctx)
}

// TopSnapshot implements topui.Source for the gateway's own terminal.
func (g *Gateway) TopSnapshot() top.Snapshot { return g.top().Snapshot() }

func (g *Gateway) fillTop(s *top.Snapshot) {
	s.Gateway.Draining = g.isDraining()
	if g.ws != nil {
		g.ws.ClientMu.RLock()
		s.Gateway.Clients = len(g.ws.Clients)
		g.ws.ClientMu.RUnlock()
	}
	if g.ai != nil {
		for _, p := range g.ai.ProviderSlots() {
			if p.Limit <= 0 && p.InFlight == 0 && p.Waiting == 0 {
				continue
			}
			s.Slots = append(s.Slots, top.Slots{Provider: p.Provider, Model: p.Model,
				Used: int(p.InFlight), Limit: p.Limit, Waiting: int(p.Waiting)})
		}
		sort.Slice(s.Slots, func(i, j int) bool {
			return s.Slots[i].Provider+"/"+s.Slots[i].Model < s.Slots[j].Provider+"/"+s.Slots[j].Model
		})
	}
	live, done := g.turns().LiveTurns()
	for _, t := range live {
		v := g.topTurn(t)
		if !t.Running {
			v.State = top.StateQueued
		}
		s.Turns = append(s.Turns, v)
	}
	for _, t := range done {
		v := g.topTurn(t.liveTurnView)
		v.Seconds = max(t.EndedAt.Sub(t.StartedAt).Seconds(), 0)
		v.Steps, v.Stats.ToolsActive = nil, nil
		switch {
		case t.Outcome == TurnStopped:
			v.State = top.StateStopped
		case t.Failed:
			v.State = top.StateFailed
		default:
			v.State = top.StateDone
		}
		s.Finished = append(s.Finished, v)
	}
	s.Plugins = g.topPlugins()
	s.Services = g.topServices()
	s.Jobs, s.JobModels, s.Failures = g.topJobs(time.Now()), g.topJobModels(), g.topFailures()
}

// topTurn describes one turn. A household member's turn shows that it runs
// and what it costs, not what it is about (docs/top.md, "Members").
func (g *Gateway) topTurn(t liveTurnView) top.Turn {
	v := top.Turn{ID: t.ID, Session: t.SessionKey, Kind: topKind(t.TurnSnapshot), Parent: t.ParentSessionKey,
		StartedAt: t.StartedAt, Stats: t.Stats, ContextTokens: t.Stats.LastPrompt, Request: t.Preview, Steps: t.Steps}
	if t.Stats.Model != "" && g.ai != nil {
		v.ContextWindow = g.ai.ContextWindowFor(t.Stats.Provider, t.Stats.Model)
	}
	if t.Principal.IsMember() {
		v.Private, v.Name, v.Request, v.Steps = true, "(member)", "", nil
		return v
	}
	v.Name = g.topName(t.TurnSnapshot)
	if t.Running && t.RanAt.IsZero() {
		v.StartedAt = t.StartedAt
	}
	return v
}

func topKind(t TurnSnapshot) string {
	switch t.Kind {
	case TurnKindScheduled:
		return "cron"
	case TurnKindSubAgent:
		return "sub"
	case TurnKindWake:
		return "wake"
	case TurnKindInteractive:
		switch t.Source {
		case "websocket":
			return "app"
		case "tui":
			return "tui"
		}
		return "chat"
	}
	return "other"
}

// topName is what a person calls the session.
func (g *Gateway) topName(t TurnSnapshot) string {
	if sc, ok := g.scheduler.(interface{ JobName(string) string }); ok && t.ScheduledJob != "" {
		if n := sc.JobName(t.ScheduledJob); n != "" {
			return n
		}
	}
	if t.Kind == TurnKindSubAgent {
		if info, ok := g.turns().SubAgent(t.SessionKey); ok && info.Label != "" {
			return info.Label
		}
		return "sub-agent"
	}
	s := &g.topSvc
	now := time.Now()
	s.mu.Lock()
	c, ok := s.names[t.SessionKey]
	s.mu.Unlock()
	if ok && now.Sub(c.at) < topNameTTL {
		return c.name
	}
	name := g.readTopName(t)
	s.mu.Lock()
	if len(s.names) > 500 {
		clear(s.names)
	}
	s.names[t.SessionKey] = cachedName{name, now}
	s.mu.Unlock()
	return name
}

func (g *Gateway) readTopName(t TurnSnapshot) string {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if svc := g.threadSvc(); svc != nil && svc.active.Load() {
		if th, err := svc.store.BySession(ctx, t.SessionKey); err == nil && th.Title != "" {
			return th.Title
		}
	}
	if g.sessions != nil {
		if ses, err := g.sessions.GetSession(t.SessionKey); err == nil && ses != nil {
			for _, k := range []string{"title", "label"} {
				if n := strings.TrimSpace(ses.Context[k]); n != "" {
					return n
				}
			}
		}
	}
	if t.Kind == TurnKindInteractive && t.Source == "websocket" {
		return "App" // its sessions carry the terminal's prefix too
	}
	switch prefix, _, _ := strings.Cut(t.SessionKey, "_"); prefix {
	case "telegram":
		return "Telegram"
	case "tui":
		return "Terminal"
	case "topic":
		if store := g.topicStore(); store != nil {
			if tp, err := store.GetBySession(t.SessionKey); err == nil && tp != nil {
				return tp.Name
			}
		}
	case "heartbeat":
		return "heartbeat"
	}
	if t.Source != "" && t.Kind == TurnKindInteractive {
		return t.Source
	}
	return t.SessionKey
}

func (g *Gateway) topDatabases() []top.DatabaseFile {
	if g.config == nil {
		return nil
	}
	env := maintenance.HousekeepingEnv{Cfg: g.config, DBPath: g.config.Database.Path}
	var out []top.DatabaseFile
	for _, t := range env.Targets() {
		if t.Member != "" || t.Path == "" {
			continue // how much a member has stored is theirs
		}
		out = append(out, top.DatabaseFile{Name: t.Name + ".db", Path: t.Path})
	}
	return out
}

// topServers lists the providers that may be oMLX: OpenAI-compatible ones
// on this machine or the local network.
func (g *Gateway) topServers() []top.ServerConfig {
	cfg := g.currentConfig()
	if cfg == nil {
		return nil
	}
	var out []top.ServerConfig
	for _, p := range cfg.AI.Providers {
		if p.Type != "openai" || !ai.IsLocalServer(p.BaseURL) {
			continue
		}
		key := p.AdminAPIKey
		if key == "" {
			key = p.APIKey
		}
		out = append(out, top.ServerConfig{Name: p.Name, URL: p.BaseURL, Key: key})
	}
	return out
}

func (g *Gateway) topPlugins() []top.Plugin {
	runs := activity.Default().Runs()
	var out []top.Plugin
	for _, p := range g.pluginList() {
		v := top.Plugin{Name: p.Name(), State: hoststat.OK, Tiles: len(p.Entry.Tiles), Running: p.Busy(), Runs: runs["plugin "+p.Name()]}
		if p.Entry.Tick != nil {
			v.Every = p.Entry.Tick.EverySeconds
		}
		switch {
		case p.Entry.Disabled:
			v.State = "disabled"
		case !p.Loaded():
			v.State = "error"
			if p.Err != nil {
				v.Detail = p.Err.Error()
			}
		default:
			v.Version, v.Tools = p.Manifest.Version, len(p.Manifest.Tools)
		}
		out = append(out, v)
	}
	bad := map[string]bool{}
	for _, n := range g.pluginTileProblems() {
		bad[strings.SplitN(strings.TrimPrefix(n, "plugin."), ".", 2)[0]] = true
	}
	timers := map[string]bool{}
	for _, n := range g.pluginTimerProblems() {
		timers[strings.SplitN(n, " ", 2)[0]] = true
	}
	for i := range out {
		if out[i].State != hoststat.OK {
			continue
		}
		if bad[out[i].Name] {
			out[i].State, out[i].Detail = hoststat.Warn, "a tile shows an error"
		} else if timers[out[i].Name] {
			out[i].State, out[i].Detail = hoststat.Warn, "its timer fails"
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// topServices returns the health checks of a few seconds ago, and has them
// read again in the background when they are older: some ask the adapters,
// and a snapshot must not wait for one.
func (g *Gateway) topServices() []top.Service {
	s := &g.topSvc
	s.mu.Lock()
	first := s.servicesAt.IsZero()
	due := time.Since(s.servicesAt) > topServicesTTL && !s.refreshing
	s.refreshing = s.refreshing || due
	out := s.services
	s.mu.Unlock()
	if !due {
		return out
	}
	read := func() []top.Service {
		list := g.readTopServices()
		s.mu.Lock()
		s.services, s.servicesAt, s.refreshing = list, time.Now(), false
		s.mu.Unlock()
		return list
	}
	if first {
		return read()
	}
	go read()
	return out
}

func (g *Gateway) readTopServices() []top.Service {
	now := time.Now()
	var out []top.Service
	add := func(c hoststat.Check, ok bool) {
		if ok {
			out = append(out, top.Service{Name: c.Name, State: c.State, Detail: c.Detail})
		}
	}
	if g.channelManager != nil {
		st := g.channelManager.GetStatus()
		ids := make([]string, 0, len(st))
		for id := range st {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			state := hoststat.Warn
			switch st[id].Status {
			case channels.StatusOnline:
				state = hoststat.OK
			case channels.StatusError, channels.StatusOffline:
				state = hoststat.Crit
			}
			out = append(out, top.Service{Name: id, State: state, Detail: strings.TrimSpace(string(st[id].Status) + "  " + st[id].Message)})
		}
	}
	if sc, ok := g.scheduler.(interface {
		Next() (int, string, time.Time)
	}); ok {
		n, name, at := sc.Next()
		d := fmt.Sprintf("%d jobs", n)
		if name != "" {
			d += fmt.Sprintf(", next %s at %s", name, at.Local().Format("15:04:05"))
		}
		out = append(out, top.Service{Name: "scheduler", State: hoststat.OK, Detail: d})
	}
	add(g.homeCheck(now))
	add(g.itemActionsCheck(now))
	add(g.pluginsCheck())
	add(g.pushCheck())
	add(g.camerasCheck())
	if g.cognition.BrainEnabled() {
		out = append(out, top.Service{Name: "brain", State: hoststat.OK, Detail: "open"})
	}
	return out
}

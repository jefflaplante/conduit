package top

import (
	"context"
	"os"
	"runtime"
	"sort"
	"sync"
	"time"

	"conduit/internal/activity"
	"conduit/internal/hoststat"
)

// Options wire a Collector to its gateway.
type Options struct {
	Version string
	// DiskPath is a directory on the disk to report.
	DiskPath string
	// Tracker is the live record, nil = activity.Default().
	Tracker *activity.Tracker
	// Fill adds what only the gateway knows: turns (without their live
	// state), plugins, services, slots, clients. It is called for every
	// snapshot and must not block.
	Fill func(*Snapshot)
	// Databases lists the database files to size.
	Databases func() []DatabaseFile
	// Servers lists the self-hosted model servers; asked again for every
	// snapshot, so a changed key counts at once.
	Servers func() []ServerConfig
	// Redact masks credentials in a command line.
	Redact func(string) string

	// ProcRoot is "/proc" unless a test says otherwise.
	ProcRoot string
	Now      func() time.Time
}

// DatabaseFile names a database.
type DatabaseFile struct{ Name, Path string }

const (
	// watchFor is how long after a snapshot somebody still counts as
	// looking.
	watchFor = 10 * time.Second
	// The history's sampling: often while somebody looks, else just
	// enough for the day's lines.
	sampleWatched = time.Second
	sampleIdle    = 10 * time.Second
	// fresh is how old a snapshot's process figures may be: several
	// viewers share one reading.
	fresh = 800 * time.Millisecond
	// commandMax bounds a shown command line.
	commandMax = 300
)

// Collector gathers snapshots.
type Collector struct {
	o       Options
	pid     int
	started time.Time
	cpu     *activity.Series
	rss     *activity.Series
	linux   bool
	reader  procReader

	mu      sync.Mutex // guards what follows
	watched time.Time
	light   lightSample
	procs   []Proc
	procsAt time.Time
	cpuSeen map[int]cpuMark
	gc      gcMark
	pollers map[string]*omlxPoller
	askCtx  context.Context
	wake    chan struct{}
}

type cpuMark struct {
	start   float64
	cpu     float64
	at      time.Time
	percent float64
}

// lightSample is what the history needs.
type lightSample struct {
	at          time.Time
	total, idle float64 // CPU seconds, for the next difference
	hostPercent float64
	selfPercent float64
	rss         uint64
	threads     int
	selfCPU     float64
	selfAt      time.Time
}

// New returns a collector. Run it for the history; Snapshot works without.
func New(o Options) *Collector {
	if o.Tracker == nil {
		o.Tracker = activity.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	c := &Collector{
		o: o, pid: os.Getpid(), started: o.Now(),
		cpu: activity.NewGauge(), rss: activity.NewGauge(),
		linux:   runtime.GOOS == "linux" || o.ProcRoot != "",
		cpuSeen: map[int]cpuMark{}, pollers: map[string]*omlxPoller{},
		askCtx: context.Background(), wake: make(chan struct{}, 1),
	}
	if o.ProcRoot == "" {
		o.ProcRoot = "/proc"
	}
	c.reader = procReader{root: o.ProcRoot, pageSize: uint64(os.Getpagesize())}
	return c
}

// Run samples until ctx ends.
func (c *Collector) Run(ctx context.Context) {
	c.mu.Lock()
	c.askCtx = ctx
	c.mu.Unlock()
	t := time.NewTimer(0)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-c.wake:
		}
		c.mu.Lock()
		now := c.o.Now()
		c.sampleLocked(now)
		next := sampleIdle
		if now.Sub(c.watched) < watchFor {
			next = sampleWatched
		}
		c.mu.Unlock()
		if !t.Stop() {
			select {
			case <-t.C:
			default:
			}
		}
		t.Reset(next)
	}
}

// Watch marks that somebody is looking: the history samples every second
// for the next ten.
func (c *Collector) Watch() {
	c.mu.Lock()
	idle := c.o.Now().Sub(c.watched) >= watchFor
	c.watched = c.o.Now()
	c.mu.Unlock()
	if idle {
		select {
		case c.wake <- struct{}{}:
		default:
		}
	}
}

// sampleLocked takes a light sample and adds it to the history.
func (c *Collector) sampleLocked(now time.Time) {
	if !c.linux {
		return
	}
	prev := c.light
	if !prev.at.IsZero() && now.Sub(prev.at) < 500*time.Millisecond {
		return
	}
	s := prev
	s.at = now
	if total, idle, ok := c.reader.cpuTimes(); ok {
		if d := total - prev.total; prev.total > 0 && d > 0 {
			s.hostPercent = min(max(100*(1-(idle-prev.idle)/d), 0), 100)
		}
		s.total, s.idle = total, idle
	}
	if st, ok := c.reader.stat(c.pid); ok {
		if d := now.Sub(prev.at).Seconds(); !prev.at.IsZero() && d > 0 {
			s.selfPercent = max(100*(st.cpu-prev.selfCPU)/d, 0)
		}
		s.selfCPU, s.rss, s.threads = st.cpu, st.rss, st.threads
	}
	c.light = s
	from := prev.at
	if from.IsZero() || now.Sub(from) > time.Minute {
		from = now
	}
	if prev.total > 0 {
		c.cpu.Add(from, now, s.hostPercent)
	}
	c.rss.Add(from, now, float64(s.rss))
}

// Snapshot gathers everything now.
func (c *Collector) Snapshot() Snapshot {
	c.Watch()
	now := c.o.Now()
	s := Snapshot{Time: now}
	s.Gateway = Gateway{Version: c.o.Version, PID: c.pid, UptimeSeconds: int64(now.Sub(c.started).Seconds())}

	calls := c.o.Tracker.Calls()
	s.Servers = c.servers(now, calls)
	recent := c.o.Tracker.Recent(time.Hour)
	s.Models = activity.Models(calls, recent)

	if c.o.Fill != nil {
		c.o.Fill(&s)
	}
	names := decorateTurns(&s, calls, now)

	c.mu.Lock()
	c.sampleLocked(now)
	c.readProcsLocked(now)
	s.Procs = append([]Proc(nil), c.procs...)
	light := c.light
	c.gcLocked(&s.Process, now)
	c.mu.Unlock()

	c.host(&s.Host, light)
	c.process(&s, light, now)
	for i := range s.Procs {
		if n, ok := names[s.Procs[i].Session]; ok {
			s.Procs[i].SessionTag = n.name
		}
	}
	for i := range s.Servers {
		for j := range s.Servers[i].Requests {
			r := &s.Servers[i].Requests[j]
			if n, ok := names[r.Session]; ok {
				r.Name, r.Private = n.name, n.private
			}
		}
	}
	c.llm(&s, calls, recent, now)
	if c.o.Databases != nil {
		for _, f := range c.o.Databases() {
			if fi, err := os.Stat(f.Path); err == nil {
				d := Database{Name: f.Name, Bytes: fi.Size()}
				if w, err := os.Stat(f.Path + "-wal"); err == nil {
					d.WALBytes = w.Size()
				}
				s.Databases = append(s.Databases, d)
			}
		}
	}
	track := func(x *activity.Series) Track {
		// The second under way is not over: a rate would read low.
		end := now.Add(-time.Second)
		return Track{Live: x.Points(end, time.Second, LivePoints), Hour: x.Points(end, HourStep, HourPoints), Day: x.Points(end, DayStep, DayPoints)}
	}
	s.History = History{Tokens: track(c.o.Tracker.Output()), CPU: track(c.cpu), Memory: track(c.rss)}
	for _, v := range s.History.Memory.Day {
		s.Process.PeakRSSBytes = max(s.Process.PeakRSSBytes, uint64(v))
	}
	s.Process.PeakRSSBytes = max(s.Process.PeakRSSBytes, s.Process.RSSBytes)
	if s.Turns == nil {
		s.Turns = []Turn{}
	}
	if s.Finished == nil {
		s.Finished = []Turn{}
	}
	return s
}

func (c *Collector) host(h *Host, l lightSample) {
	st := hoststat.Read(c.o.DiskPath)
	h.CPUs = st.CPUs
	h.Supported = st.MemTotalBytes > 0
	if !h.Supported {
		return
	}
	h.CPUPercent = l.hostPercent
	for _, p := range []struct {
		dst *float64
		src *float64
	}{{&h.Load1, st.Load1}, {&h.Load5, st.Load5}, {&h.Load15, st.Load15}} {
		if p.src != nil {
			*p.dst = *p.src
		}
	}
	h.MemTotalBytes, h.MemUsedBytes = st.MemTotalBytes, st.MemTotalBytes-min(st.MemAvailableBytes, st.MemTotalBytes)
	h.DiskTotalBytes, h.DiskUsedBytes = st.DiskTotalBytes, st.DiskTotalBytes-min(st.DiskFreeBytes, st.DiskTotalBytes)
}

func (c *Collector) process(s *Snapshot, l lightSample, _ time.Time) {
	p := &s.Process
	p.CPUPercent, p.RSSBytes, p.Threads = l.selfPercent, l.rss, l.threads
	for i := range s.Procs {
		pr := &s.Procs[i]
		if pr.Depth == 0 {
			p.OpenFiles = pr.OpenFiles
			pr.CPUPercent = l.selfPercent
			continue
		}
		p.Children++
		p.ChildRSSBytes += pr.RSSBytes
		p.ChildCPUPercent += pr.CPUPercent
	}
	if c.linux {
		p.OpenFilesAllowed = c.reader.fileLimit(c.pid)
	}
}

// readProcsLocked refreshes the process list.
func (c *Collector) readProcsLocked(now time.Time) {
	if !c.linux || (!c.procsAt.IsZero() && now.Sub(c.procsAt) < fresh) {
		return
	}
	c.procsAt = now
	tags := c.o.Tracker.Procs()
	stats, depth := c.reader.tree(c.pid)
	up := c.reader.uptime()
	seen := make(map[int]cpuMark, len(stats))
	byPID := make(map[int]activity.ProcTag, len(stats))
	c.procs = c.procs[:0:0]
	for i, st := range stats {
		p := Proc{PID: st.pid, PPID: st.ppid, Depth: depth[i], RSSBytes: st.rss, Threads: st.threads,
			Seconds: st.cpu, Age: max(up-st.start, 0), OpenFiles: c.reader.openFiles(st.pid)}
		m := cpuMark{start: st.start, cpu: st.cpu, at: now}
		if old, ok := c.cpuSeen[st.pid]; ok && old.start == st.start && now.Sub(old.at) > 0 {
			m.percent = max(100*(st.cpu-old.cpu)/now.Sub(old.at).Seconds(), 0)
		} else if p.Age > 0.05 {
			// Not seen before: its average so far.
			m.percent = 100 * st.cpu / p.Age
		}
		p.CPUPercent = m.percent
		seen[st.pid] = m
		tag, ok := tags[st.pid]
		if !ok {
			tag = byPID[st.ppid] // a child belongs to whoever started its parent
		}
		byPID[st.pid] = tag
		p.Owner, p.Session, p.TurnID = tag.Owner, tag.Session, tag.TurnID
		if depth[i] == 0 {
			p.Owner = "gateway"
		}
		p.Command = c.reader.command(st)
		if c.o.Redact != nil {
			p.Command = c.o.Redact(p.Command)
		}
		p.Command = clip(p.Command, commandMax)
		c.procs = append(c.procs, p)
	}
	c.cpuSeen = seen
}

// servers asks the model servers and joins their requests with calls.
func (c *Collector) servers(now time.Time, calls []activity.CallView) []Server {
	if c.o.Servers == nil {
		return nil
	}
	cfgs := c.o.Servers()
	c.mu.Lock()
	ctx := c.askCtx
	list := make([]*omlxPoller, 0, len(cfgs))
	keep := map[string]*omlxPoller{}
	for _, cfg := range cfgs {
		p := c.pollers[cfg.Name]
		if p == nil || p.cfg != cfg {
			var err error
			if p, err = newOMLXPoller(cfg); err != nil {
				continue
			}
		}
		keep[cfg.Name] = p
		list = append(list, p)
	}
	c.pollers = keep
	c.mu.Unlock()
	var out []Server
	for _, p := range list {
		p.Ask(ctx, now)
		if s, ok := p.Latest(now); ok {
			joinServer(&s, calls)
			out = append(out, s)
		}
	}
	return out
}

func (c *Collector) llm(s *Snapshot, calls []activity.CallView, recent []activity.FinishedCall, now time.Time) {
	l := &s.LLM
	for _, v := range calls {
		if v.Stage == activity.StageWaiting {
			l.Waiting++
			continue
		}
		l.Active++
		if v.Stage == activity.StageWriting {
			l.TokensPerSecond += v.TokensPerSecond
			l.Estimated = l.Estimated || !v.Measured
		}
	}
	for _, sl := range s.Slots {
		if sl.Limit > 0 {
			l.SlotLimit += sl.Limit
			l.SlotsUsed += sl.Used
		}
	}
	var first []float64
	var tok, sec float64
	for _, f := range recent {
		l.Calls++
		if f.Failed {
			l.Errors++
		}
		l.PromptTokens += f.PromptTokens
		l.CachedTokens += f.CachedTokens
		l.OutputTokens += f.OutputTokens
		l.CostUSD += f.CostUSD
		if f.TokensPerSecond > 0 {
			tok += float64(f.OutputTokens)
			sec += float64(f.OutputTokens) / f.TokensPerSecond
		}
		if f.FirstTokenSeconds > 0 {
			first = append(first, f.FirstTokenSeconds)
		}
	}
	if sec > 0 {
		l.ReplySpeed = tok / sec
	}
	sort.Float64s(first)
	if n := len(first); n > 0 {
		l.FirstP50 = first[(n-1)/2]
		l.FirstP95 = first[min(int(float64(n)*0.95), n-1)]
	}
	for _, v := range c.o.Tracker.Output().Points(now, 10*time.Second, 360) {
		l.Peak = max(l.Peak, v)
	}
	l.Peak = max(l.Peak, l.TokensPerSecond)
}

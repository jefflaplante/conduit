//go:build manual

// perfbench drives a whole gateway, in process, against a fake Anthropic
// API and records a performance baseline: turn latency percentiles, time to
// first token, how long the gateway takes to relay a streamed delta,
// throughput, allocations and CPU per turn.
//
// Everything outside the gateway is mocked or local: the model is
// fake_anthropic.go (the real Anthropic provider talks to it over HTTP),
// the tool is Read on a temp workspace, the database is a fresh SQLite file
// in a temp directory. Nothing leaves the machine.
//
//	go run -tags manual ./test/scripts/perfbench            # all scenarios
//	go run -tags manual ./test/scripts/perfbench -scenario stream -profiles /tmp/prof
//
// See README.md beside this file.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"conduit/internal/auth"
	"conduit/internal/config"
	"conduit/internal/gateway"
	"conduit/internal/sessions"
)

type scenario struct {
	Name     string
	About    string
	Clients  int // concurrent sessions, one connection each
	Turns    int // turns per client
	Deltas   int
	Bytes    int
	Delay    time.Duration
	Tools    int
	Watchers int  // extra live connections watching each session
	Live     bool // connections declare threads.v1 + threads.live.v1
	Windows  bool // report first and last tenth separately (session growth)
}

func scenarios(scale float64) []scenario {
	n := func(v int) int {
		if s := int(float64(v) * scale); s > 1 {
			return s
		}
		return 1
	}
	return []scenario{
		{Name: "stream", About: "1 client, 200 deltas of 24 B as fast as the model sends them",
			Clients: 1, Turns: n(300), Deltas: 200, Bytes: 24},
		{Name: "stream-paced", About: "1 client, 60 deltas 5 ms apart (a realistic token rate)",
			Clients: 1, Turns: n(30), Deltas: 60, Bytes: 24, Delay: 5 * time.Millisecond},
		{Name: "stream-long", About: "1 client, 4000 deltas of 24 B (a ~96 KB reply)",
			Clients: 1, Turns: n(40), Deltas: 4000, Bytes: 24, Live: true},
		{Name: "tools", About: "1 client, 3 tool rounds (Read) then a 50-delta reply",
			Clients: 1, Turns: n(200), Deltas: 50, Bytes: 24, Tools: 3},
		{Name: "concurrent", About: "16 clients in their own sessions, 200 deltas each",
			Clients: 16, Turns: n(60), Deltas: 200, Bytes: 24},
		{Name: "fanout", About: "1 session mirrored to 8 other live connections, 200 deltas",
			Clients: 1, Turns: n(150), Deltas: 200, Bytes: 24, Watchers: 8, Live: true},
		{Name: "session-growth", About: "1 session, many short turns: does a turn slow as history grows?",
			Clients: 1, Turns: n(1500), Deltas: 5, Bytes: 24, Windows: true},
	}
}

type result struct {
	Scenario string `json:"scenario"`
	About    string `json:"about"`
	Turns    int    `json:"turns"`
	Errors   int    `json:"errors"`

	WallSeconds  float64 `json:"wall_seconds"`
	TurnsPerSec  float64 `json:"turns_per_sec"`
	DeltasPerSec float64 `json:"deltas_per_sec"`

	TurnMs  pct `json:"turn_ms"`
	TTFTMs  pct `json:"ttft_ms"`
	RelayMs pct `json:"delta_relay_ms"`

	FirstTenthTurnMsP50 float64 `json:"first_tenth_turn_ms_p50,omitempty"`
	LastTenthTurnMsP50  float64 `json:"last_tenth_turn_ms_p50,omitempty"`

	CPUMsPerTurn     float64 `json:"cpu_ms_per_turn"`
	AllocsPerTurn    float64 `json:"allocs_per_turn"`
	AllocKBPerTurn   float64 `json:"alloc_kb_per_turn"`
	GCCycles         uint32  `json:"gc_cycles"`
	GCPauseMs        float64 `json:"gc_pause_ms"`
	LogBytesPerTurn  float64 `json:"log_bytes_per_turn"`
	ModelCallsPerTrn float64 `json:"model_calls_per_turn"`
	ReqKBPerCall     float64 `json:"model_request_kb_per_call"`
	DeltasDelivered  int64   `json:"deltas_delivered"`
	MirrorDeltas     int64   `json:"mirror_deltas_delivered,omitempty"`
	DBSizeKB         int64   `json:"db_size_kb"`
}

type pct struct {
	P50 float64 `json:"p50"`
	P95 float64 `json:"p95"`
	P99 float64 `json:"p99"`
	Max float64 `json:"max"`
}

func percentiles(d []time.Duration) pct {
	if len(d) == 0 {
		return pct{}
	}
	s := append([]time.Duration(nil), d...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	at := func(q float64) float64 {
		i := int(q*float64(len(s))+0.5) - 1
		if i < 0 {
			i = 0
		}
		if i >= len(s) {
			i = len(s) - 1
		}
		return ms(s[i])
	}
	return pct{P50: at(0.50), P95: at(0.95), P99: at(0.99), Max: ms(s[len(s)-1])}
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

type env struct {
	dir     string
	wsURL   string
	token   string
	fake    *fakeAnthropic
	logFile *os.File
	dbPath  string
	cancel  context.CancelFunc
	stopped chan struct{}
}

func freePort() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func startEnv(logs string) *env {
	dir, err := os.MkdirTemp("", "conduit-perfbench-")
	if err != nil {
		log.Fatal(err)
	}
	e := &env{dir: dir, fake: newFakeAnthropic(), stopped: make(chan struct{})}
	data := filepath.Join(dir, "data")
	ws := filepath.Join(dir, "workspace")
	for _, d := range []string{data, filepath.Join(ws, "notes"), filepath.Join(ws, "memory")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			log.Fatal(err)
		}
	}
	// A workspace the size of a small real one: the prompt builder reads it.
	files := map[string]string{
		"SOUL.md":        "# Soul\n\n" + strings.Repeat("You are a careful, concise assistant.\n", 40),
		"USER.md":        "# User\n\n" + strings.Repeat("The user is a synthetic benchmark persona.\n", 30),
		"AGENTS.md":      "# Agents\n\n" + strings.Repeat("Follow the workspace conventions.\n", 60),
		"TOOLS.md":       "# Tools\n\n" + strings.Repeat("Use tools when they help.\n", 40),
		"MEMORY.md":      "# Memory\n\n" + strings.Repeat("- A synthetic fact about project alpha.\n", 80),
		"notes/bench.md": strings.Repeat("A line of synthetic notes for the Read tool.\n", 60),
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(ws, name), []byte(body), 0o600); err != nil {
			log.Fatal(err)
		}
	}

	os.Setenv("CONDUIT_DATA_DIR", data)
	os.Setenv("CONDUIT_TOKEN_SECRET", strings.Repeat("ab", 32))

	port := freePort()
	e.dbPath = filepath.Join(data, "gateway.db")
	cfgJSON := map[string]any{
		"port":     port,
		"data_dir": data,
		"database": map[string]any{"path": e.dbPath},
		"ai": map[string]any{
			"default_provider": "anthropic",
			"providers": []any{map[string]any{
				"name": "anthropic", "type": "anthropic", "api_key": "bench-not-a-key",
				"model": "claude-sonnet-4-6", "base_url": e.fake.URL(),
			}},
		},
		// Without agent.history the gateway sends the model no history at
		// all (a zero budget); these are config.DefaultHistoryConfig's values.
		"agent": map[string]any{"history": map[string]any{
			"max_tokens": 16000, "min_messages": 4, "max_messages": 100, "chars_per_token": 4,
		}},
		"workspace": map[string]any{"context_dir": ws},
		"tools": map[string]any{
			"enabled_tools":   []string{"Read", "Glob", "Find", "MemorySearch", "Context"},
			"max_tool_chains": 25,
			"sandbox":         map[string]any{"workspace_dir": ws, "allowed_paths": []string{ws}},
		},
		"rateLimiting": map[string]any{"enabled": false},
		"channels":     []any{},
	}
	raw, _ := json.MarshalIndent(cfgJSON, "", "  ")
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		log.Fatal(err)
	}

	// Gateway logs go where they go in production: to a file descriptor.
	// Their cost is part of the baseline; -logs discard takes it out.
	switch logs {
	case "discard":
		log.SetOutput(io.Discard)
		devnull, _ := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
		e.logFile = devnull
	default:
		f, err := os.Create(filepath.Join(dir, "gateway.log"))
		if err != nil {
			log.Fatal(err)
		}
		e.logFile = f
		log.SetOutput(f)
	}
	// The gateway also prints to stdout and stderr directly; both follow
	// the log. perfbench keeps a copy of the real stdout for its report.
	if fd, err := syscall.Dup(1); err == nil {
		out = os.NewFile(uintptr(fd), "stdout")
	}
	_ = syscall.Dup2(int(e.logFile.Fd()), 1)
	_ = syscall.Dup2(int(e.logFile.Fd()), 2)

	cfg, err := config.Load(cfgPath)
	if err != nil {
		fatal("config: %v", err)
	}

	// An owner token, made the way `conduit token create` makes one.
	store, err := sessions.NewStore(e.dbPath)
	if err != nil {
		fatal("store: %v", err)
	}
	settings, err := auth.ResolveTokenStore(cfg)
	if err != nil {
		fatal("token store: %v", err)
	}
	tok, err := auth.NewTokenStorage(store.DB(), settings.Secret).CreateToken(auth.CreateTokenRequest{
		ClientName: "perfbench", Metadata: map[string]string{"role": "owner"}})
	if err != nil {
		fatal("token: %v", err)
	}
	e.token = tok.Token
	store.Close()

	gw, err := gateway.New(cfg)
	if err != nil {
		fatal("gateway: %v", err)
	}
	gw.SetConfigPath(cfgPath)
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	go func() {
		defer close(e.stopped)
		if err := gw.Start(ctx); err != nil && ctx.Err() == nil {
			fatal("gateway stopped: %v", err)
		}
	}()

	base := fmt.Sprintf("127.0.0.1:%d", port)
	deadline := time.Now().Add(20 * time.Second)
	for {
		resp, err := http.Get("http://" + base + "/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			fatal("gateway did not become healthy: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	e.wsURL = "ws://" + base + "/ws"
	return e
}

func (e *env) stop() {
	e.cancel()
	select {
	case <-e.stopped:
	case <-time.After(15 * time.Second):
	}
	e.fake.Close()
}

func (e *env) logBytes() int64 {
	if st, err := e.logFile.Stat(); err == nil {
		return st.Size()
	}
	return 0
}

func (e *env) dbBytes() int64 {
	var n int64
	for _, suffix := range []string{"", "-wal"} {
		if st, err := os.Stat(e.dbPath + suffix); err == nil {
			n += st.Size()
		}
	}
	return n
}

var out = os.Stdout

func fatal(format string, a ...any) {
	fmt.Fprintf(out, "perfbench: "+format+"\n", a...)
	os.Exit(1)
}

func cpuTime() time.Duration {
	var ru syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

func runScenario(e *env, sc scenario, profiles string) result {
	// Connections and sessions are set up before the clock starts.
	type lane struct {
		c        *client
		watchers []*client
	}
	lanes := make([]lane, sc.Clients)
	for i := range lanes {
		c, err := dial(e, sc.Live)
		if err != nil {
			fatal("%s: dial: %v", sc.Name, err)
		}
		if err := c.createSession(); err != nil {
			fatal("%s: session: %v", sc.Name, err)
		}
		lanes[i].c = c
		for w := 0; w < sc.Watchers; w++ {
			wc, err := dial(e, true)
			if err != nil {
				fatal("%s: watcher dial: %v", sc.Name, err)
			}
			if err := wc.watch(c.session); err != nil {
				fatal("%s: watch: %v", sc.Name, err)
			}
			go wc.drain()
			lanes[i].watchers = append(lanes[i].watchers, wc)
		}
	}
	// One warm-up turn per lane: prompt caches, prepared statements.
	for _, l := range lanes {
		if _, err := l.c.turn(sc, -1); err != nil {
			fatal("%s: warm-up turn: %v", sc.Name, err)
		}
	}

	var stopProfile func()
	if profiles != "" {
		f, err := os.Create(filepath.Join(profiles, sc.Name+".cpu.pprof"))
		if err == nil && pprof.StartCPUProfile(f) == nil {
			stopProfile = func() { pprof.StopCPUProfile(); f.Close() }
		}
	}

	runtime.GC()
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	cpu0, log0 := cpuTime(), e.logBytes()
	calls0 := e.fake.streamCalls.Load() + e.fake.plainCalls.Load()
	req0 := e.fake.reqBytes.Load()
	start := time.Now()

	var mu sync.Mutex
	var turns, ttfts, relays []time.Duration
	byIndex := make([][]time.Duration, sc.Turns)
	var errs int
	var deltas int64
	var wg sync.WaitGroup
	for _, l := range lanes {
		wg.Add(1)
		go func(c *client) {
			defer wg.Done()
			for t := 0; t < sc.Turns; t++ {
				tr, err := c.turn(sc, t)
				mu.Lock()
				if err != nil {
					errs++
					if errs == 1 {
						fmt.Fprintf(out, "  first error: %v\n", err)
					}
				} else {
					turns = append(turns, tr.total)
					ttfts = append(ttfts, tr.ttft)
					relays = append(relays, tr.relay...)
					byIndex[t] = append(byIndex[t], tr.total)
					deltas += int64(tr.deltas)
				}
				mu.Unlock()
				if err != nil {
					return
				}
			}
		}(l.c)
	}
	wg.Wait()

	wall := time.Since(start)
	cpu := cpuTime() - cpu0
	runtime.ReadMemStats(&m1)
	if stopProfile != nil {
		stopProfile()
	}
	if profiles != "" {
		if f, err := os.Create(filepath.Join(profiles, sc.Name+".allocs.pprof")); err == nil {
			_ = pprof.Lookup("allocs").WriteTo(f, 0)
			f.Close()
		}
	}

	var mirror int64
	for _, l := range lanes {
		// Give mirrors a moment to drain what is still in flight.
		for _, w := range l.watchers {
			deadline := time.Now().Add(2 * time.Second)
			want := int64((sc.Turns + 1) * sc.Deltas)
			for w.mirrorDeltas.Load() < want && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			mirror += w.mirrorDeltas.Load()
			w.close()
		}
		l.c.close()
	}

	n := float64(len(turns))
	if n == 0 {
		n = 1
	}
	calls := e.fake.streamCalls.Load() + e.fake.plainCalls.Load() - calls0
	r := result{
		Scenario: sc.Name, About: sc.About, Turns: len(turns), Errors: errs,
		WallSeconds:  wall.Seconds(),
		TurnsPerSec:  float64(len(turns)) / wall.Seconds(),
		DeltasPerSec: float64(deltas) / wall.Seconds(),
		TurnMs:       percentiles(turns), TTFTMs: percentiles(ttfts), RelayMs: percentiles(relays),
		CPUMsPerTurn:     ms(cpu) / n,
		AllocsPerTurn:    float64(m1.Mallocs-m0.Mallocs) / n,
		AllocKBPerTurn:   float64(m1.TotalAlloc-m0.TotalAlloc) / 1024 / n,
		GCCycles:         m1.NumGC - m0.NumGC,
		GCPauseMs:        float64(m1.PauseTotalNs-m0.PauseTotalNs) / 1e6,
		LogBytesPerTurn:  float64(e.logBytes()-log0) / n,
		ModelCallsPerTrn: float64(calls) / n,
		DeltasDelivered:  deltas,
		MirrorDeltas:     mirror,
		DBSizeKB:         e.dbBytes() / 1024,
	}
	if calls > 0 {
		r.ReqKBPerCall = float64(e.fake.reqBytes.Load()-req0) / 1024 / float64(calls)
	}
	if sc.Windows && sc.Turns >= 20 {
		w := sc.Turns / 10
		var first, last []time.Duration
		for i := 0; i < w; i++ {
			first = append(first, byIndex[i]...)
			last = append(last, byIndex[sc.Turns-1-i]...)
		}
		r.FirstTenthTurnMsP50 = percentiles(first).P50
		r.LastTenthTurnMsP50 = percentiles(last).P50
	}
	return r
}

func main() {
	only := flag.String("scenario", "all", "scenario name, a comma-separated list, or all")
	scale := flag.Float64("scale", 1, "multiply every scenario's turn count")
	profiles := flag.String("profiles", "", "directory for per-scenario CPU and allocation profiles")
	jsonOut := flag.String("json", "", "write results as JSON to this file")
	logs := flag.String("logs", "file", "gateway logs: file (as in production) or discard")
	keep := flag.Bool("keep", false, "keep the temp directory (database, log)")
	flag.Parse()

	// The gateway's stderr is redirected to its log; keep our own stdout.
	if *profiles != "" {
		if err := os.MkdirAll(*profiles, 0o755); err != nil {
			log.Fatal(err)
		}
	}
	e := startEnv(*logs)
	if !*keep {
		defer os.RemoveAll(e.dir)
	}

	want := map[string]bool{}
	for _, s := range strings.Split(*only, ",") {
		want[strings.TrimSpace(s)] = true
	}
	// Idle cost: the gateway's own timers with one client connected and
	// nothing to do.
	idleCPU := -1.0
	if want["all"] || want["idle"] {
		fmt.Fprintf(out, "running %-15s 10 s with one connected client and no turns\n", "idle")
		c, err := dial(e, true)
		if err != nil {
			fatal("idle: dial: %v", err)
		}
		go c.drain()
		time.Sleep(time.Second)
		c0 := cpuTime()
		time.Sleep(10 * time.Second)
		idleCPU = ms(cpuTime()-c0) / 10
		c.close()
	}
	var results []result
	for _, sc := range scenarios(*scale) {
		if !want["all"] && !want[sc.Name] {
			continue
		}
		fmt.Fprintf(out, "running %-15s %s\n", sc.Name, sc.About)
		results = append(results, runScenario(e, sc, *profiles))
	}
	e.stop()

	fmt.Fprintf(out, "\n%s, %d CPUs, %s/%s, logs=%s\n\n", runtime.Version(), runtime.NumCPU(), runtime.GOOS, runtime.GOARCH, *logs)
	fmt.Fprintln(out, "| scenario | turns | err | turns/s | deltas/s | turn p50 | p95 | p99 ms | TTFT p50 | p95 ms | relay p50 | p95 | p99 ms | CPU ms/turn | allocs/turn | KB/turn | log B/turn | calls/turn | req KB/call |")
	fmt.Fprintln(out, "|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|")
	for _, r := range results {
		fmt.Fprintf(out, "| %s | %d | %d | %.1f | %.0f | %.1f | %.1f | %.1f | %.1f | %.1f | %.2f | %.2f | %.2f | %.2f | %.0f | %.0f | %.0f | %.1f | %.1f |\n",
			r.Scenario, r.Turns, r.Errors, r.TurnsPerSec, r.DeltasPerSec,
			r.TurnMs.P50, r.TurnMs.P95, r.TurnMs.P99, r.TTFTMs.P50, r.TTFTMs.P95,
			r.RelayMs.P50, r.RelayMs.P95, r.RelayMs.P99,
			r.CPUMsPerTurn, r.AllocsPerTurn, r.AllocKBPerTurn, r.LogBytesPerTurn, r.ModelCallsPerTrn, r.ReqKBPerCall)
	}
	if idleCPU >= 0 {
		fmt.Fprintf(out, "\nidle: %.2f ms of CPU per second (%.2f%% of one core)\n", idleCPU, idleCPU/10)
	}
	for _, r := range results {
		if r.FirstTenthTurnMsP50 > 0 {
			fmt.Fprintf(out, "\n%s: turn p50 %.1f ms over the first tenth of turns, %.1f ms over the last tenth (db %d KB)\n",
				r.Scenario, r.FirstTenthTurnMsP50, r.LastTenthTurnMsP50, r.DBSizeKB)
		}
		if r.MirrorDeltas > 0 {
			fmt.Fprintf(out, "%s: %d deltas to the starter, %d mirrored to watchers\n", r.Scenario, r.DeltasDelivered, r.MirrorDeltas)
		}
	}
	if *jsonOut != "" {
		raw, _ := json.MarshalIndent(map[string]any{
			"go": runtime.Version(), "cpus": runtime.NumCPU(), "os": runtime.GOOS, "arch": runtime.GOARCH,
			"logs": *logs, "idle_cpu_ms_per_sec": idleCPU, "results": results,
		}, "", "  ")
		if err := os.WriteFile(*jsonOut, append(raw, '\n'), 0o644); err != nil {
			fatal("write %s: %v", *jsonOut, err)
		}
	}
}

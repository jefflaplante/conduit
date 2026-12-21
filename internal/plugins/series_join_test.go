package plugins

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/principal"
)

// fakeSeriesRun is a plugin with two metrics (FAKE_MODE=series): "up"
// rises by a day, "echo" is up of the day before. $FAKE_SERIES=broken
// refuses, =off keeps "echo" from the agent.
func fakeSeriesRun(verb string) int {
	out := json.NewEncoder(os.Stdout)
	schema := map[string]any{"type": "object"}
	if verb == "manifest" {
		_ = out.Encode(Manifest{Protocol: 1, Name: os.Getenv("CONDUIT_PLUGIN"), Version: "1", Description: "Series.",
			Tools: []Tool{{Name: "series", Description: "Series.", Effect: "read", InputSchema: schema, Share: true}}})
		return 0
	}
	data, _ := io.ReadAll(os.Stdin)
	var req struct {
		Args struct {
			Metrics  []string `json:"metrics"`
			From, To string
			Grain    string `json:"grain"`
		} `json:"args"`
		Context CallContext `json:"context"`
	}
	_ = json.Unmarshal(data, &req)
	if os.Getenv("FAKE_SERIES") == "broken" {
		_ = out.Encode(CallResult{OK: false, Error: "the store is locked"})
		return 0
	}
	type point struct {
		Date  string  `json:"date"`
		Value float64 `json:"value"`
	}
	vals := []float64{3, 1, 4, 1, 5, 9, 2, 6}
	day := func(i int) string {
		return time.Date(2026, 3, 1+i, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)
	}
	res := map[string]any{}
	var ms, held []map[string]any
	for _, m := range req.Args.Metrics {
		if m == "echo" && os.Getenv("FAKE_SERIES") == "off" && req.Context.Origin == OriginAgent {
			held = append(held, map[string]any{"id": m, "why": "the owner keeps it from the agent"})
			continue
		}
		var pts []point
		for i, v := range vals {
			if m == "echo" {
				i++
			}
			pts = append(pts, point{day(i), v})
		}
		ms = append(ms, map[string]any{"id": m, "label": m, "unit": "x|y", "points": pts})
	}
	res["metrics"], res["withheld"] = ms, held
	raw, _ := json.Marshal(res)
	_ = out.Encode(CallResult{OK: true, Data: raw})
	return 0
}

func seriesPlugins(t *testing.T, modes ...string) []*Plugin {
	t.Helper()
	var cfg config.PluginsConfig
	fake := fakeEntry(t, "series")
	// The first run of a new binary is slow on a busy macOS machine.
	fake.TimeoutSeconds = 30
	for i, m := range modes {
		e := fake
		e.Env = maps.Clone(fake.Env)
		e.Name = fmt.Sprintf("s%d", i+1)
		e.Env["FAKE_SERIES"] = m
		cfg.Entries = append(cfg.Entries, e)
	}
	return Load(context.Background(), cfg, "", nil)
}

func joinOf(pairs ...string) map[string]any {
	var list []any
	for _, p := range pairs {
		plugin, metric, _ := strings.Cut(p, ".")
		list = append(list, map[string]any{"plugin": plugin, "metric": metric})
	}
	return map[string]any{"series": list, "from": "2026-03-01", "to": "2026-03-31"}
}

func TestSeriesJoin(t *testing.T) {
	t.Parallel()
	join, ok := NewSeriesJoin(seriesPlugins(t, "", "off", "broken"))
	if !ok {
		t.Fatal("no plugin offers series")
	}
	ctx := principal.With(context.Background(), principal.Owner)
	res, err := join.Execute(ctx, joinOf("s1.up", "s1.echo", "s2.up", "s2.echo", "s3.up"))
	if err != nil || !res.Success {
		t.Fatalf("%v %+v", err, res)
	}
	for _, want := range []string{
		"| date | s1.up (x/y) | s1.echo (x/y) | s2.up (x/y) |",
		"| 2026-03-01 | 3 |  | 3 |",
		"| 2026-03-02 | 1 | 3 | 1 |",
		"s1.up and s2.up: n=8, r=1.00",
		"s2.echo is not here: the owner keeps it from the agent",
		"s3: the store is locked",
	} {
		if !strings.Contains(res.Content, want) {
			t.Errorf("missing %q in\n%s", want, res.Content)
		}
	}
	// echo follows up by one day, so shifted by one they are the same.
	for _, p := range res.Data["pairs"].([]joinPair) {
		if p.A == "s1.up" && p.B == "s1.echo" {
			if p.N != 7 || p.Next == nil || math.Abs(*p.Next-1) > 1e-9 || p.R == nil || math.Abs(*p.R) > 0.9 {
				t.Errorf("up and echo: %+v", p)
			}
		}
	}
	member, err := principal.Member("m_kid")
	if err != nil {
		t.Fatal(err)
	}
	if !join.UntrustedOutput() || !join.ReadOnly() || member.ToolAllowed(SeriesJoinName) {
		t.Error("SeriesJoin must be an untrusted read that members never get")
	}
}

func TestSeriesJoinRefuses(t *testing.T) {
	t.Parallel()
	join, _ := NewSeriesJoin(seriesPlugins(t, "", "broken"))
	with := func(m map[string]any, k string, v any) map[string]any { m[k] = v; return m }
	for want, args := range map[string]map[string]any{
		"1 to 8":             {},
		"no plugin":          joinOf("s9.up"),
		"named twice":        joinOf("s1.up", "s1.up"),
		"day or week":        with(joinOf("s1.up"), "grain", "month"),
		"at most 400":        with(joinOf("s1.up"), "from", "2020-01-01"),
		"use YYYY":           with(joinOf("s1.up"), "to", "today"),
		"none of the series": joinOf("s2.up"),
	} {
		res, err := join.Execute(context.Background(), args)
		if err != nil || res.Success || !strings.Contains(res.Error, want) {
			t.Errorf("%v: %v %+v, want %q", args, err, res, want)
		}
	}
	if _, ok := NewSeriesJoin([]*Plugin{loaded(t, fakeEntry(t, ""))}); ok {
		t.Error("SeriesJoin offered with no series")
	}
}

func TestCorrelate(t *testing.T) {
	at := func(vs ...float64) map[string]float64 {
		m := map[string]float64{}
		for i, v := range vs {
			m[time.Date(2026, 3, 1+i, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)] = v
		}
		return m
	}
	// Worked by hand: means 3 and 4, sxy 9, sxx 10, syy 10.
	if n, r := correlate(at(1, 2, 3, 4, 5), at(2, 4, 3, 5, 6), 0); n != 5 || r == nil || math.Abs(*r-0.9) > 1e-12 {
		t.Errorf("n=%d r=%v, want 0.9", n, r)
	}
	if n, r := correlate(at(1, 2, 3, 4), at(1, 2, 3, 4), 0); n != 4 || r != nil {
		t.Errorf("four days are too few: n=%d r=%v", n, r)
	}
	if _, r := correlate(at(1, 2, 3, 4, 5), at(0.1, 0.1, 0.1, 0.1, 0.1), 0); r != nil {
		t.Errorf("a flat column has no r: %v", *r)
	}
}

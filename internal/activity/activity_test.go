package activity

import (
	"context"
	"math"
	"os/exec"
	"sync"
	"testing"
	"time"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTest() (*Tracker, *clock) {
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	return New(c.now), c
}

func near(t *testing.T, what string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Fatalf("%s = %v, want %v ± %v", what, got, want, tol)
	}
}

func TestCallStagesAndSpeeds(t *testing.T) {
	tr, ck := newTest()
	ctx, turn := tr.StartTurn(context.Background(), "t1", "tui_a")
	c := tr.Begin(ctx, "studio", "m", "depth0")
	ck.add(2 * time.Second)
	if v := tr.Calls()[0]; v.Stage != StageWaiting || v.Seconds != 2 || v.TurnID != "t1" || v.Session != "tui_a" {
		t.Fatalf("waiting: %+v", v)
	}
	c.Sent()
	ck.add(3 * time.Second)
	if v := tr.Calls()[0]; v.Stage != StageReading || v.StageSeconds != 3 {
		t.Fatalf("reading: %+v", v)
	}
	// 50 tokens a second, 4 bytes each, thinking first.
	for i := 0; i < 501; i++ {
		k := Text
		if i < 250 {
			k = Thinking
		}
		c.Chunk(k, 4)
		if i == 100 {
			if v := tr.Calls()[0]; !v.Thinking || v.Stage != StageWriting {
				t.Fatalf("thinking: %+v", v)
			}
		}
		if i < 500 {
			ck.add(20 * time.Millisecond)
		}
	}
	v := tr.Calls()[0]
	near(t, "live rate", v.TokensPerSecond, 50, 2)
	near(t, "live tokens", float64(v.OutputTokens), 501, 1)
	if v.Thinking {
		t.Fatal("still thinking")
	}

	// A stall shows as a falling rate.
	ck.add(2 * time.Second)
	near(t, "after 2s stall", tr.Calls()[0].TokensPerSecond, 25, 2)
	ck.add(3 * time.Second)
	near(t, "after 5s stall", tr.Calls()[0].TokensPerSecond, 0, 0.01)

	// The stall came after the last chunk: it is not writing time.
	c.End(Result{PromptTokens: 100, CachedTokens: 900, OutputTokens: 501, CostUSD: 0.5})
	c.End(Result{OutputTokens: 9999}) // ignored
	if len(tr.Calls()) != 0 {
		t.Fatal("call still live")
	}
	f := tr.Recent(time.Hour)
	if len(f) != 1 || f[0].FirstTokenSeconds != 3 {
		t.Fatalf("recent: %+v", f)
	}
	near(t, "final rate", f[0].TokensPerSecond, 50, 0.01)
	s := turn.End()
	if s.Calls != 1 || s.OutputTokens != 501 || s.CachedTokens != 900 || s.CostUSD != 0.5 || s.Model != "m" {
		t.Fatalf("turn: %+v", s)
	}
	near(t, "turn rate", s.TokensPerSecond, 50, 0.01)
	if _, ok := tr.TurnStats("t1"); ok {
		t.Fatal("turn still live")
	}
}

func TestServerTimingWins(t *testing.T) {
	tr, ck := newTest()
	c := tr.Begin(context.Background(), "p", "m", "")
	c.Sent()
	ck.add(time.Second)
	c.End(Result{PromptTokens: 1000, OutputTokens: 60, Server: ServerTiming{GenerationTokensPerSecond: 30, PromptTokensPerSecond: 500, TimeToFirstToken: 0.7}})
	f := tr.Recent(time.Hour)[0]
	if f.TokensPerSecond != 30 || f.PromptTokensPerSecond != 500 || f.FirstTokenSeconds != 0.7 {
		t.Fatalf("%+v", f)
	}
}

// Speeds that cannot be known stay unknown instead of being invented.
func TestUnknownSpeeds(t *testing.T) {
	tr, ck := newTest()
	// Not streamed.
	c := tr.Begin(context.Background(), "p", "a", "")
	c.Sent()
	ck.add(10 * time.Second)
	c.End(Result{OutputTokens: 500})
	// A tool call sent as one finished line.
	c = tr.Begin(context.Background(), "p", "b", "")
	c.Sent()
	ck.add(10 * time.Second)
	c.Chunk(ToolArgs, 4000)
	c.End(Result{OutputTokens: 1000})
	// Thinking the server counted but did not send: only what was written
	// after it counts.
	c = tr.Begin(context.Background(), "p", "c", "")
	c.Sent()
	ck.add(10 * time.Second)
	c.Chunk(Text, 200)
	ck.add(time.Second)
	c.Chunk(Text, 200)
	c.End(Result{OutputTokens: 1101, HiddenTokens: 1000})
	r := tr.Recent(time.Hour)
	if r[0].TokensPerSecond != 0 || r[1].TokensPerSecond != 0 {
		t.Fatalf("invented a speed: %+v", r)
	}
	near(t, "hidden thinking", r[2].TokensPerSecond, 100, 0.01)
	if tr.ratios["p/c"] != 0 {
		t.Fatal("learned a ratio from hidden thinking")
	}
}

func TestRatioIsLearned(t *testing.T) {
	tr, ck := newTest()
	run := func() CallView {
		c := tr.Begin(context.Background(), "p", "m", "")
		c.Sent()
		for i := 0; i < 100; i++ {
			c.Chunk(Text, 8)
			ck.add(50 * time.Millisecond)
		}
		v := tr.Calls()[0]
		c.End(Result{OutputTokens: 100})
		return v
	}
	if v := run(); v.OutputTokens != 200 {
		t.Fatalf("first estimate %d", v.OutputTokens)
	}
	if v := run(); v.OutputTokens != 100 {
		t.Fatalf("learned estimate %d", v.OutputTokens)
	}
}

func TestToolsAndCleanup(t *testing.T) {
	tr, ck := newTest()
	ctx, turn := tr.StartTurn(context.Background(), "t1", "s")
	a, b := StartTool(ctx, "Bash"), StartTool(ctx, "Read")
	ck.add(time.Second)
	b.End(false)
	b.End(false)
	s := turn.Stats()
	if s.ToolCalls != 1 || len(s.ToolsActive) != 1 || s.ToolsActive[0].Name != "Bash" || s.ToolsActive[0].Seconds != 1 || s.LastTool != "Read" {
		t.Fatalf("%+v", s)
	}
	tr.Begin(ctx, "p", "m", "") // left open, as by a panic
	turn.End()
	if len(tr.Calls()) != 0 {
		t.Fatal("orphan call")
	}
	a.End(true)
	if StartTool(ctx, "Late") != nil || StartTool(context.Background(), "x") != nil {
		t.Fatal("tool outside a running turn")
	}
}

func TestProcTags(t *testing.T) {
	tr := New(nil)
	ctx, _ := tr.StartTurn(context.Background(), "t1", "s")
	cmd := exec.Command("sleep", "0.3")
	done := make(chan error)
	go func() { done <- tr.Run(ctx, cmd, "Bash") }()
	ok := false
	for i := 0; i < 100 && !ok; i++ {
		time.Sleep(2 * time.Millisecond)
		for _, p := range tr.Procs() {
			ok = p.Owner == "Bash" && p.Session == "s" && p.TurnID == "t1"
		}
	}
	if !ok {
		t.Fatal("process not tagged")
	}
	if err := <-done; err != nil || len(tr.Procs()) != 0 {
		t.Fatal("tag left behind", err)
	}
	if err := tr.Run(ctx, exec.Command("/does/not/exist"), "x"); err == nil {
		t.Fatal("no error")
	}
	if r := tr.Runs(); r["Bash"].Runs != 1 || r["Bash"].LastSeconds < 0.2 || r["x"].Errors != 1 {
		t.Fatalf("%+v", r)
	}
}

func TestModelsAndPrune(t *testing.T) {
	tr, ck := newTest()
	for i := 0; i < 4; i++ {
		c := tr.Begin(context.Background(), "p", "m", "")
		c.Sent()
		ck.add(time.Duration(i+1) * time.Second)
		c.Chunk(Text, 4)
		ck.add(2 * time.Second)
		c.Chunk(Text, 4)
		c.End(Result{PromptTokens: 10, OutputTokens: 101, Failed: i == 3})
	}
	tr.Begin(context.Background(), "p", "m", "")
	m := Models(tr.Calls(), tr.Recent(time.Hour))
	if len(m) != 1 || m[0].Calls != 4 || m[0].Errors != 1 || m[0].Waiting != 1 || m[0].FirstTokenP50 != 2 || m[0].FirstTokenP95 != 4 {
		t.Fatalf("%+v", m)
	}
	near(t, "reply speed", m[0].TokensPerSecond, 50, 0.01)
	ck.add(2 * time.Hour)
	if len(tr.Recent(time.Hour)) != 0 {
		t.Fatal("old calls kept")
	}
}

func TestNilSafe(t *testing.T) {
	var tr *Tracker
	ctx, turn := tr.StartTurn(context.Background(), "a", "b")
	c := tr.Begin(ctx, "p", "m", "")
	c.Sent()
	c.SetRequestID("x")
	c.Chunk(Text, 1)
	c.End(Result{})
	c.Abandon()
	StartTool(ctx, "x").End(false)
	turn.End()
	tr.Calls()
	tr.Recent(time.Hour)
	tr.Procs()
	if WithCall(ctx, nil) != ctx {
		t.Fatal("nil call put on ctx")
	}
}

func BenchmarkChunk(b *testing.B) {
	c := New(nil).Begin(context.Background(), "p", "m", "")
	c.Sent()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		c.Chunk(Text, 4)
	}
}

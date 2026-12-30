package activity

import (
	"context"
	"testing"
	"time"
)

func TestSeries(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0) // a multiple of 10 s
	r := NewRate()
	r.Add(t0, t0.Add(10*time.Second), 500)
	r.Add(t0.Add(15*time.Second), t0.Add(15*time.Second), 20)
	p := r.Points(t0.Add(15*time.Second), time.Second, 16)
	if p[0] != 50 || p[9] != 50 || p[10] != 0 || p[15] != 20 {
		t.Fatalf("%v", p)
	}
	if p = r.Points(t0.Add(15*time.Second), 10*time.Second, 3); p[0] != 0 || p[1] != 30 || p[2] != 22 { // windows end now
		t.Fatalf("%v", p)
	}
	g := NewGauge()
	g.Add(t0, t0.Add(4*time.Second), 10)
	g.Add(t0.Add(4*time.Second), t0.Add(10*time.Second), 20)
	if p = g.Points(t0.Add(12*time.Second), time.Second, 13); p[0] != 10 || p[3] != 10 || p[4] != 20 || p[12] != 20 {
		t.Fatalf("%v", p)
	}
	// The ring moves on; a late value for a lost slot is dropped.
	r.Add(t0.Add(time.Hour), t0.Add(time.Hour), 1)
	r.Add(t0, t0, 1)
	if p = r.Points(t0.Add(time.Hour), time.Second, 300); p[299] != 1 || p[0] != 0 {
		t.Fatalf("%v", p[290:])
	}
	if p = r.Points(t0.Add(time.Hour), time.Minute, 1440); len(p) != 1440 || p[1439] == 0 {
		t.Fatal("day")
	}
}

// A tool call that arrives whole after a pause is spread over the pause,
// so it reads as the speed it was written at, not as a spike.
func TestLargePieceIsNotASpike(t *testing.T) {
	tr, ck := newTest()
	c := tr.Begin(context.Background(), "p", "m", "")
	c.Sent()
	c.Chunk(Text, 40)
	ck.add(20 * time.Second)
	c.Chunk(ToolArgs, 4000) // ~1000 tokens in 20 s
	near(t, "live", tr.Calls()[0].TokensPerSecond, 50, 1)
	near(t, "history", tr.Output().Points(ck.now(), time.Second, 10)[5], 50, 1)
}

func TestUnstreamedCallIsDrawnWhereItRan(t *testing.T) {
	tr, ck := newTest()
	c := tr.Begin(context.Background(), "p", "m", "")
	c.Sent()
	ck.add(20 * time.Second)
	c.End(Result{OutputTokens: 400, Server: ServerTiming{GenerationTokensPerSecond: 40}})
	p := tr.Output().Points(ck.now().Add(-time.Second), time.Second, 20)
	near(t, "writing", p[15], 40, 0.01)
	near(t, "reading", p[5], 0, 0.01)
}

func TestSteps(t *testing.T) {
	tr, _ := newTest()
	ctx, turn := tr.StartTurn(context.Background(), "a", "s")
	for i := 0; i < maxSteps+5; i++ {
		StartTool(ctx, "Read").End(i == 0)
	}
	c := tr.Begin(ctx, "p", "m", "depth1")
	c.Sent()
	c.End(Result{OutputTokens: 3})
	s := turn.Steps()
	if len(s) != maxSteps || s[0].Failed || s[maxSteps-1].Kind != "call" || s[maxSteps-1].OutputTokens != 3 {
		t.Fatalf("%d %+v", len(s), s[maxSteps-1])
	}
}

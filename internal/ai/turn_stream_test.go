package ai

import (
	"context"
	"strings"
	"sync"
	"testing"

	"conduit/internal/config"
)

// roundStreamEngine stands in for the tool loop: one later round, asked
// for the way tools.roundTrip asks (turn stream → round stream).
type roundStreamEngine struct {
	mu       sync.Mutex
	sawTurn  bool
	firstHit int
}

func (e *roundStreamEngine) HandleToolCallFlow(ctx context.Context, provider Provider, req *GenerateRequest, resp *GenerateResponse) (ConversationResponse, error) {
	callCtx := ctx
	if ts := TurnStreamFrom(ctx); ts != nil {
		e.mu.Lock()
		e.sawTurn = true
		e.mu.Unlock()
		callCtx = WithRoundStream(ctx, ts.Round(func() {
			e.mu.Lock()
			e.firstHit++
			e.mu.Unlock()
		}))
	}
	r, err := provider.GenerateResponse(callCtx, req)
	if err != nil {
		return nil, err
	}
	total := resp.Usage
	total.Add(r.Usage)
	return &SimpleConversationResponse{Content: r.Content, Usage: &total, Steps: 2}, nil
}

// twoRoundProvider answers the first call with text and a tool call and
// the second with the final text; it streams whenever it is asked to.
type twoRoundProvider struct {
	mu       sync.Mutex
	calls    int
	streamed []bool
}

func (p *twoRoundProvider) Name() string { return "primary" }

func (p *twoRoundProvider) next(streamed bool) *GenerateResponse {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	p.streamed = append(p.streamed, streamed)
	if p.calls == 1 {
		return &GenerateResponse{Content: "Checking.", ToolCalls: tlToolCall}
	}
	return &GenerateResponse{Content: "All done."}
}

func (p *twoRoundProvider) GenerateResponse(ctx context.Context, req *GenerateRequest) (*GenerateResponse, error) {
	return p.next(false), nil
}

func (p *twoRoundProvider) GenerateResponseStreaming(ctx context.Context, req *GenerateRequest, onDelta StreamCallback) (*GenerateResponse, error) {
	r := p.next(true)
	if onDelta != nil {
		for _, w := range strings.SplitAfter(r.Content, " ") {
			onDelta(w, false)
		}
		onDelta("", true)
	}
	return r, nil
}

func newRoundStreamRouter(t *testing.T) (*Router, *roundStreamEngine, *twoRoundProvider) {
	t.Helper()
	eng, p := &roundStreamEngine{}, &twoRoundProvider{}
	r, err := NewRouterWithExecution(config.AIConfig{}, nil, eng)
	if err != nil {
		t.Fatal(err)
	}
	r.RegisterProvider("primary", p)
	r.mu.Lock()
	r.providerMeta["primary"] = ProviderMeta{Name: "primary", Type: "anthropic", DefaultModel: tlModel}
	r.mu.Unlock()
	return r, eng, p
}

func TestStreamedTurnStreamsRoundAfterTools(t *testing.T) {
	r, eng, p := newRoundStreamRouter(t)
	var mu sync.Mutex
	var got strings.Builder
	resp, err := r.GenerateResponseStreaming(context.Background(), newFallbackSession(t), "go", "primary", tlModel,
		func(d string, _ bool) { mu.Lock(); got.WriteString(d); mu.Unlock() })
	if err != nil {
		t.Fatal(err)
	}
	if len(p.streamed) != 2 || !p.streamed[0] || !p.streamed[1] {
		t.Fatalf("streamed calls = %v, want both rounds streamed", p.streamed)
	}
	// The second round's text is set off from the first by a blank line.
	if want := "Checking.\n\nAll done."; got.String() != want {
		t.Errorf("streamed text = %q, want %q", got.String(), want)
	}
	if resp.GetContent() != "All done." {
		t.Errorf("final content = %q", resp.GetContent())
	}
	if eng.firstHit != 1 {
		t.Errorf("first-text hook ran %d times, want 1", eng.firstHit)
	}
}

// A turn that does not stream must not write into the stream of the turn
// whose context it was started from (a sub-agent, say).
func TestUnstreamedTurnClearsInheritedTurnStream(t *testing.T) {
	r, eng, p := newRoundStreamRouter(t)
	leaked := false
	parent := WithTurnStream(context.Background(), NewTurnStream(func(string, bool) { leaked = true }))
	if _, err := r.GenerateResponseWithToolsAndProgress(parent, newFallbackSession(t), "go", "primary", tlModel, nil); err != nil {
		t.Fatal(err)
	}
	if eng.sawTurn || leaked {
		t.Errorf("unstreamed turn saw the parent's stream (sawTurn=%v leaked=%v)", eng.sawTurn, leaked)
	}
	for i, s := range p.streamed {
		if s {
			t.Errorf("call %d was streamed in an unstreamed turn", i+1)
		}
	}
}

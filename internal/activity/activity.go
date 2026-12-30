// Package activity keeps what the gateway is doing right now, in memory:
// the turns that run, the model calls inside them and how fast each one
// writes, the tools under way and the child processes they started. It is
// what `conduit top` (docs/top.md) reads.
//
// There is one tracker per process, like monitoring.Perf(): the places
// that know something (the turn runner, the router, the provider stream
// readers, the tool engine, the code that starts processes) report to
// Default() and none of them needs to be handed it. It holds counts,
// times, names and ids only: never a prompt, a reply, tool arguments or a
// command line. Standard library only.
//
// Every method is safe on a nil receiver and for concurrent use.
package activity

import (
	"context"
	"sort"
	"sync"
	"time"
)

const (
	// recentWindow is how far back finished calls count in ModelStats.
	recentWindow = time.Hour
	// recentMax bounds the finished calls kept; past it the oldest go
	// first and an hour's figures cover less than an hour.
	recentMax = 4096
)

// Tracker is the live record. Use Default; New is for tests.
type Tracker struct {
	now func() time.Time

	mu     sync.Mutex
	turns  map[string]*Turn
	calls  map[*Call]struct{}
	procs  map[int]ProcTag
	runs   map[string]*RunStats
	recent []FinishedCall
	ratios map[string]float64 // route -> output tokens per byte
	nextID uint64
	output *Series
}

// New returns an empty tracker reading the time from now (nil = time.Now).
func New(now func() time.Time) *Tracker {
	if now == nil {
		now = time.Now
	}
	return &Tracker{
		now:    now,
		turns:  map[string]*Turn{},
		calls:  map[*Call]struct{}{},
		procs:  map[int]ProcTag{},
		runs:   map[string]*RunStats{},
		ratios: map[string]float64{},
		output: NewRate(),
	}
}

// Output is the output tokens of every call over time: estimates from the
// stream, and for a call that was not streamed its reported count over the
// time it took.
func (t *Tracker) Output() *Series {
	if t == nil {
		return nil
	}
	return t.output
}

var std = New(nil)

// Default is the process's tracker.
func Default() *Tracker { return std }

type turnKey struct{}

// Turn is one running turn.
type Turn struct {
	t           *Tracker
	id, session string

	mu       sync.Mutex
	ended    bool
	stats    TurnStats
	tools    map[*Tool]struct{}
	genTok   float64
	genSec   float64
	lastTool string
	steps    []Step
}

// maxSteps is how many of a turn's latest steps are kept.
const maxSteps = 40

// Step is one finished model call or tool call of a turn.
type Step struct {
	Kind    string  `json:"kind"` // "call" or "tool"
	Name    string  `json:"name"` // the model or the tool
	Seconds float64 `json:"seconds"`
	Failed  bool    `json:"failed,omitempty"`
	// For a call:
	OutputTokens    int     `json:"output_tokens,omitempty"`
	TokensPerSecond float64 `json:"tokens_per_second,omitempty"`
	Phase           string  `json:"phase,omitempty"`
}

// Steps returns the turn's latest steps, oldest first.
func (tn *Turn) Steps() []Step {
	if tn == nil {
		return nil
	}
	tn.mu.Lock()
	defer tn.mu.Unlock()
	return append([]Step(nil), tn.steps...)
}

// addStep keeps st. Caller holds tn.mu.
func (tn *Turn) addStep(st Step) {
	if len(tn.steps) >= maxSteps {
		tn.steps = append(tn.steps[:0], tn.steps[1:]...)
	}
	tn.steps = append(tn.steps, st)
}

// TurnStats sums a turn so far.
type TurnStats struct {
	// Calls counts finished model calls, Errors those that failed.
	Calls  int `json:"calls"`
	Errors int `json:"errors,omitempty"`
	// PromptTokens were read by the model, CachedTokens came from its
	// prompt cache instead, OutputTokens were written.
	PromptTokens int     `json:"prompt_tokens"`
	CachedTokens int     `json:"cached_tokens"`
	OutputTokens int     `json:"output_tokens"`
	CostUSD      float64 `json:"cost_usd,omitempty"`
	// TokensPerSecond is the writing speed over the turn's finished
	// calls whose speed is known, weighted by tokens; 0 = unknown.
	TokensPerSecond float64 `json:"tokens_per_second,omitempty"`
	// Provider and Model served the latest call.
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	// LastPrompt is the latest call's whole prompt, cached part included.
	LastPrompt int `json:"last_prompt_tokens,omitempty"`

	ToolCalls   int        `json:"tool_calls"`
	ToolErrors  int        `json:"tool_errors,omitempty"`
	LastTool    string     `json:"last_tool,omitempty"`
	ToolsActive []ToolView `json:"tools_active,omitempty"`
}

// StartTurn records a turn and returns a context that ties the calls,
// tools and processes under it to it. End it with Turn.End.
func (t *Tracker) StartTurn(ctx context.Context, id, session string) (context.Context, *Turn) {
	if t == nil {
		return ctx, nil
	}
	tn := &Turn{t: t, id: id, session: session, tools: map[*Tool]struct{}{}}
	t.mu.Lock()
	t.turns[id] = tn
	t.mu.Unlock()
	return context.WithValue(ctx, turnKey{}, tn), tn
}

// TurnFrom is the turn ctx belongs to, or nil.
func TurnFrom(ctx context.Context) *Turn {
	if ctx == nil {
		return nil
	}
	tn, _ := ctx.Value(turnKey{}).(*Turn)
	return tn
}

// End removes the turn and whatever it left open (a call or tool that
// panicked) and returns its final figures.
func (tn *Turn) End() TurnStats {
	if tn == nil {
		return TurnStats{}
	}
	tn.t.mu.Lock()
	delete(tn.t.turns, tn.id)
	for c := range tn.t.calls {
		if c.turn == tn {
			delete(tn.t.calls, c)
		}
	}
	tn.t.mu.Unlock()
	tn.mu.Lock()
	tn.ended = true
	tn.tools = map[*Tool]struct{}{}
	tn.mu.Unlock()
	return tn.Stats()
}

// Stats returns the turn's figures so far.
func (tn *Turn) Stats() TurnStats {
	if tn == nil {
		return TurnStats{}
	}
	now := tn.t.now()
	tn.mu.Lock()
	defer tn.mu.Unlock()
	s := tn.stats
	s.LastTool = tn.lastTool
	if tn.genSec > 0 {
		s.TokensPerSecond = tn.genTok / tn.genSec
	}
	s.ToolsActive = nil
	for tl := range tn.tools {
		s.ToolsActive = append(s.ToolsActive, ToolView{Name: tl.name, StartedAt: tl.start, Seconds: now.Sub(tl.start).Seconds()})
	}
	sort.Slice(s.ToolsActive, func(i, j int) bool { return s.ToolsActive[i].StartedAt.Before(s.ToolsActive[j].StartedAt) })
	return s
}

// TurnStats returns a running turn's figures, false when it is not running.
func (t *Tracker) TurnStats(id string) (TurnStats, bool) {
	if t == nil {
		return TurnStats{}, false
	}
	t.mu.Lock()
	tn := t.turns[id]
	t.mu.Unlock()
	if tn == nil {
		return TurnStats{}, false
	}
	return tn.Stats(), true
}

func (tn *Turn) addCall(f FinishedCall) {
	if tn == nil {
		return
	}
	tn.mu.Lock()
	defer tn.mu.Unlock()
	s := &tn.stats
	s.Calls++
	if f.Failed {
		s.Errors++
	}
	s.PromptTokens += f.PromptTokens
	s.CachedTokens += f.CachedTokens
	s.OutputTokens += f.OutputTokens
	s.CostUSD += f.CostUSD
	s.Provider, s.Model = f.Provider, f.Model
	if n := f.PromptTokens + f.CachedTokens; n > 0 {
		s.LastPrompt = n
	}
	tn.genTok += f.genTokens
	tn.genSec += f.genSeconds
	tn.addStep(Step{Kind: "call", Name: f.Model, Phase: f.Phase, Seconds: f.Seconds, Failed: f.Failed,
		OutputTokens: f.OutputTokens, TokensPerSecond: f.TokensPerSecond})
}

// Tool is one tool call under way.
type Tool struct {
	tn    *Turn
	name  string
	start time.Time
}

// ToolView describes a running tool.
type ToolView struct {
	Name      string    `json:"name"`
	StartedAt time.Time `json:"started_at"`
	Seconds   float64   `json:"seconds"`
}

// StartTool records a tool call of ctx's turn; nil outside a turn.
func StartTool(ctx context.Context, name string) *Tool {
	tn := TurnFrom(ctx)
	if tn == nil {
		return nil
	}
	tl := &Tool{tn: tn, name: name, start: tn.t.now()}
	tn.mu.Lock()
	defer tn.mu.Unlock()
	if tn.ended {
		return nil
	}
	tn.tools[tl] = struct{}{}
	return tl
}

// End finishes the tool call. A second End is a no-op.
func (tl *Tool) End(failed bool) {
	if tl == nil {
		return
	}
	tl.tn.mu.Lock()
	defer tl.tn.mu.Unlock()
	if _, ok := tl.tn.tools[tl]; !ok {
		return
	}
	delete(tl.tn.tools, tl)
	tl.tn.stats.ToolCalls++
	if failed {
		tl.tn.stats.ToolErrors++
	}
	tl.tn.lastTool = tl.name
	tl.tn.addStep(Step{Kind: "tool", Name: tl.name, Failed: failed, Seconds: tl.tn.t.now().Sub(tl.start).Seconds()})
}

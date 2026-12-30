package activity

import (
	"context"
	"sort"
	"sync"
	"time"
)

// Stage is what a running model call is doing.
type Stage string

const (
	// StageWaiting: for one of the provider's concurrency slots.
	StageWaiting Stage = "waiting"
	// StageReading: the request is out and nothing has come back. The
	// model is reading the prompt, or queued on the server.
	StageReading Stage = "reading"
	// StageWriting: output is arriving.
	StageWriting Stage = "writing"
)

// Kind is what a piece of streamed output is.
type Kind int

const (
	Text Kind = iota
	Thinking
	ToolArgs
)

const (
	// rateWindow is how far back a call's live speed looks: long enough
	// to smooth a server that sends several tokens at a time, short
	// enough to show a stall.
	rateWindow = 4 * time.Second
	// rateStep merges the output of so long into one sample.
	rateStep = 100 * time.Millisecond
	// A finished call's speed is worked out from the stream only with
	// this much output over this much time; less says nothing.
	minGenTokens = 8
	minGenTime   = 100 * time.Millisecond
	// defaultTokensPerByte is the estimate for a model that has not
	// finished a call yet.
	defaultTokensPerByte = 0.25
	// A call teaches its model's tokens-per-byte ratio from this many
	// bytes on.
	minRatioBytes = 200
)

// Call is one model call, from the wait for a slot to its end.
type Call struct {
	t               *Tracker
	id              uint64
	turn            *Turn
	session         string
	provider, model string
	phase           string
	begun           time.Time
	ratio           float64

	mu          sync.Mutex
	ended       bool
	sent        time.Time // zero while waiting for a slot
	first, last time.Time // output seen
	bytes       [3]int
	chunks      int
	thinkBlocks int
	samples     []sample
	requestID   string
}

type sample struct {
	at    time.Time
	bytes int // cumulative
}

// Begin records a call that is about to wait for its provider's slot.
func (t *Tracker) Begin(ctx context.Context, provider, model, phase string) *Call {
	if t == nil {
		return nil
	}
	c := &Call{t: t, turn: TurnFrom(ctx), provider: provider, model: model, phase: phase, begun: t.now()}
	if c.turn != nil {
		c.session = c.turn.session
	}
	t.mu.Lock()
	t.nextID++
	c.id = t.nextID
	c.ratio = t.ratios[provider+"/"+model]
	t.calls[c] = struct{}{}
	t.mu.Unlock()
	if c.ratio == 0 {
		c.ratio = defaultTokensPerByte
	}
	return c
}

type callKey struct{}

// WithCall puts c on ctx for the code that reads the provider's stream.
func WithCall(ctx context.Context, c *Call) context.Context {
	if c == nil {
		return ctx
	}
	return context.WithValue(ctx, callKey{}, c)
}

// CallFrom is the call ctx carries, or nil.
func CallFrom(ctx context.Context) *Call {
	if ctx == nil {
		return nil
	}
	c, _ := ctx.Value(callKey{}).(*Call)
	return c
}

// Sent marks the slot as taken and the request as on its way.
func (c *Call) Sent() {
	if c == nil {
		return
	}
	now := c.t.now()
	c.mu.Lock()
	c.sent = now
	c.mu.Unlock()
}

// SetRequestID notes the server's own id for the request, so its live
// figures can be matched to this call.
func (c *Call) SetRequestID(id string) {
	if c == nil || id == "" {
		return
	}
	c.mu.Lock()
	c.requestID = id
	c.mu.Unlock()
}

// Chunk counts n bytes of streamed output. n 0 marks that the model began
// an output block without showing it (thinking a provider keeps hidden).
func (c *Call) Chunk(k Kind, n int) {
	if c == nil {
		return
	}
	now := c.t.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	since := c.last
	if c.first.IsZero() {
		c.first, since = now, now
	}
	c.last = now
	if k == Thinking && n == 0 {
		c.thinkBlocks++
	}
	if n <= 0 {
		return
	}
	c.chunks++
	c.bytes[k] += n
	// A big piece after a pause was written during it (servers send a
	// finished tool call as one line).
	c.t.output.Add(since, now, float64(n)*c.ratio)
	total := c.bytes[Text] + c.bytes[Thinking] + c.bytes[ToolArgs]
	if i := len(c.samples) - 1; i >= 0 && now.Sub(c.samples[i].at) < rateStep {
		// The sample keeps its time, so a burst cannot push it forward
		// for ever.
		c.samples[i].bytes = total
		return
	}
	c.samples = append(c.samples, sample{now, total})
	// Keep one sample from before the window as its base.
	cut := 0
	for cut+1 < len(c.samples) && now.Sub(c.samples[cut+1].at) > rateWindow {
		cut++
	}
	if cut > 0 {
		c.samples = append(c.samples[:0], c.samples[cut:]...)
	}
}

// tokens estimates the output so far. Caller holds c.mu.
func (c *Call) tokens() float64 {
	return float64(c.bytes[Text]+c.bytes[Thinking]+c.bytes[ToolArgs]) * c.ratio
}

// rate estimates tokens a second over the last rateWindow. Caller holds
// c.mu.
func (c *Call) rate(now time.Time) float64 {
	if len(c.samples) == 0 {
		return 0
	}
	from := now.Add(-rateWindow)
	base := float64(c.samples[0].bytes)
	at := c.samples[0].at
	if at.Before(from) {
		// Where the count stood when the window opened. Between two
		// samples it grew evenly: a big piece after a pause was written
		// during the pause.
		at = from
		base = float64(c.samples[len(c.samples)-1].bytes)
		for i := 1; i < len(c.samples); i++ {
			a, b := c.samples[i-1], c.samples[i]
			if b.at.After(from) {
				f := from.Sub(a.at).Seconds() / b.at.Sub(a.at).Seconds()
				base = float64(a.bytes) + f*float64(b.bytes-a.bytes)
				break
			}
		}
	}
	span := now.Sub(at)
	if span < time.Second {
		// A call that has just begun writing: over less than a second
		// a single burst would read as hundreds.
		span = time.Second
	}
	return (float64(c.samples[len(c.samples)-1].bytes) - base) * c.ratio / span.Seconds()
}

// Result is what a finished call reported.
type Result struct {
	PromptTokens, CachedTokens, OutputTokens int
	// HiddenTokens is the part of OutputTokens the server says was
	// thinking.
	HiddenTokens int
	CostUSD      float64
	Failed       bool
	Server       ServerTiming
}

// ServerTiming is what a self-hosted server measured itself (oMLX puts it
// in usage). Zero fields are unknown.
type ServerTiming struct {
	PromptTokensPerSecond     float64
	GenerationTokensPerSecond float64
	GenerationSeconds         float64
	TimeToFirstToken          float64
}

// FinishedCall is one call that ended.
type FinishedCall struct {
	EndedAt      time.Time `json:"ended_at"`
	Session      string    `json:"session,omitempty"`
	Provider     string    `json:"provider"`
	Model        string    `json:"model"`
	Phase        string    `json:"phase,omitempty"`
	Failed       bool      `json:"failed,omitempty"`
	Seconds      float64   `json:"seconds"`
	PromptTokens int       `json:"prompt_tokens"`
	CachedTokens int       `json:"cached_tokens"`
	OutputTokens int       `json:"output_tokens"`
	CostUSD      float64   `json:"cost_usd,omitempty"`
	// TokensPerSecond is the writing speed, 0 = unknown.
	TokensPerSecond float64 `json:"tokens_per_second,omitempty"`
	// PromptTokensPerSecond is the server's reading speed, 0 = unknown.
	PromptTokensPerSecond float64 `json:"prompt_tokens_per_second,omitempty"`
	// FirstTokenSeconds is the time to the first output of any kind,
	// thinking included; 0 = unknown.
	FirstTokenSeconds float64 `json:"first_token_seconds,omitempty"`

	genTokens, genSeconds float64
}

// End records the call's result and removes it from the live ones. Only
// the first End counts.
func (c *Call) End(r Result) {
	if c == nil {
		return
	}
	now := c.t.now()
	c.mu.Lock()
	if c.ended {
		c.mu.Unlock()
		return
	}
	c.ended = true
	f := FinishedCall{
		EndedAt: now, Session: c.session, Provider: c.provider, Model: c.model, Phase: c.phase,
		Failed: r.Failed, PromptTokens: r.PromptTokens, CachedTokens: r.CachedTokens,
		OutputTokens: r.OutputTokens, CostUSD: r.CostUSD,
		PromptTokensPerSecond: r.Server.PromptTokensPerSecond,
		FirstTokenSeconds:     r.Server.TimeToFirstToken,
	}
	if !c.sent.IsZero() {
		f.Seconds = now.Sub(c.sent).Seconds()
		if !c.first.IsZero() {
			f.FirstTokenSeconds = c.first.Sub(c.sent).Seconds()
		}
	}
	bytes := c.bytes[Text] + c.bytes[Thinking] + c.bytes[ToolArgs]
	// Thinking that was written but never shown: the visible bytes say
	// nothing about how many tokens there were.
	hidden := c.bytes[Thinking] == 0 && (c.thinkBlocks > 0 || r.HiddenTokens > 0)
	switch s := r.Server; {
	case s.GenerationTokensPerSecond > 0:
		f.TokensPerSecond = s.GenerationTokensPerSecond
		f.genTokens = float64(r.OutputTokens)
		f.genSeconds = f.genTokens / s.GenerationTokensPerSecond
	case !c.first.IsZero():
		out := r.OutputTokens
		if hidden && c.thinkBlocks == 0 {
			// The stream began after the thinking.
			out -= r.HiddenTokens
		}
		if span := c.last.Sub(c.first); out >= minGenTokens && span >= minGenTime {
			// The first token's own time is before the span.
			f.genTokens, f.genSeconds = float64(out-1), span.Seconds()
			f.TokensPerSecond = f.genTokens / f.genSeconds
		}
	}
	sent := c.sent
	c.mu.Unlock()

	t := c.t
	if bytes == 0 && r.OutputTokens > 0 && !sent.IsZero() {
		// Not streamed: drawn over the time it was written, or over the
		// whole call when that is not known.
		from := sent
		if f.genSeconds > 0 {
			from = now.Add(-time.Duration(min(f.genSeconds, f.Seconds) * float64(time.Second)))
		}
		t.output.Add(from, now, float64(r.OutputTokens))
	}
	t.mu.Lock()
	delete(t.calls, c)
	if !r.Failed && !hidden && bytes >= minRatioBytes && r.OutputTokens > 0 {
		key := c.provider + "/" + c.model
		got := float64(r.OutputTokens) / float64(bytes)
		if old := t.ratios[key]; old > 0 {
			got = old + 0.3*(got-old)
		}
		// A tool call that a server counts but sends in no chunk, or a
		// wrong usage block, must not throw the next estimates off.
		t.ratios[key] = min(max(got, 0.1), 1)
	}
	t.recent = append(t.recent, f)
	t.pruneLocked(now)
	t.mu.Unlock()
	c.turn.addCall(f)
}

// Abandon ends a call nobody ended (its provider panicked).
func (c *Call) Abandon() { c.End(Result{Failed: true}) }

func (t *Tracker) pruneLocked(now time.Time) {
	cut := max(len(t.recent)-recentMax, 0)
	for cut < len(t.recent) && now.Sub(t.recent[cut].EndedAt) > recentWindow {
		cut++
	}
	if cut > 0 {
		t.recent = append(t.recent[:0], t.recent[cut:]...)
	}
}

// CallView is one running call.
type CallView struct {
	Session  string `json:"session,omitempty"`
	TurnID   string `json:"turn_id,omitempty"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Phase    string `json:"phase,omitempty"`
	Stage    Stage  `json:"stage"`
	// Seconds is how long the call has run, its wait included;
	// StageSeconds how long it has been in this stage.
	Seconds      float64 `json:"seconds"`
	StageSeconds float64 `json:"stage_seconds"`
	// OutputTokens and TokensPerSecond are estimates from the bytes
	// received until Measured is set by a server's own figures.
	OutputTokens    int     `json:"output_tokens"`
	TokensPerSecond float64 `json:"tokens_per_second"`
	Measured        bool    `json:"measured,omitempty"`
	// PromptDone and PromptTotal are the prompt tokens read so far, from
	// a server that says (oMLX); PromptTokensPerSecond its reading speed.
	PromptDone            int     `json:"prompt_done,omitempty"`
	PromptTotal           int     `json:"prompt_total,omitempty"`
	PromptTokensPerSecond float64 `json:"prompt_tokens_per_second,omitempty"`
	Thinking              bool    `json:"thinking,omitempty"`
	RequestID             string  `json:"request_id,omitempty"`
}

// Calls returns the running calls, oldest first.
func (t *Tracker) Calls() []CallView {
	if t == nil {
		return nil
	}
	now := t.now()
	t.mu.Lock()
	calls := make([]*Call, 0, len(t.calls))
	for c := range t.calls {
		calls = append(calls, c)
	}
	t.mu.Unlock()
	sort.Slice(calls, func(i, j int) bool { return calls[i].id < calls[j].id })
	out := make([]CallView, 0, len(calls))
	for _, c := range calls {
		c.mu.Lock()
		if c.ended {
			c.mu.Unlock()
			continue
		}
		v := CallView{Session: c.session, Provider: c.provider, Model: c.model, Phase: c.phase,
			Seconds: now.Sub(c.begun).Seconds(), RequestID: c.requestID}
		if c.turn != nil {
			v.TurnID = c.turn.id
		}
		switch {
		case !c.first.IsZero():
			v.Stage, v.StageSeconds = StageWriting, now.Sub(c.first).Seconds()
			v.OutputTokens, v.TokensPerSecond = int(c.tokens()+0.5), c.rate(now)
			v.Thinking = c.bytes[Text] == 0 && c.bytes[ToolArgs] == 0 && (c.bytes[Thinking] > 0 || c.thinkBlocks > 0)
		case !c.sent.IsZero():
			v.Stage, v.StageSeconds = StageReading, now.Sub(c.sent).Seconds()
		default:
			v.Stage, v.StageSeconds = StageWaiting, v.Seconds
		}
		c.mu.Unlock()
		out = append(out, v)
	}
	return out
}

// Recent returns the calls that ended within d, oldest first (at most an
// hour back).
func (t *Tracker) Recent(d time.Duration) []FinishedCall {
	if t == nil {
		return nil
	}
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(now)
	i := sort.Search(len(t.recent), func(i int) bool { return now.Sub(t.recent[i].EndedAt) <= d })
	return append([]FinishedCall(nil), t.recent[i:]...)
}

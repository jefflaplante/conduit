package prompteval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"conduit/internal/ai"
	"conduit/internal/plugins"
)

// caseTime is the moment every case is asked at: Tuesday 2026-03-10.
var caseTime = time.Date(2026, 3, 10, 15, 20, 0, 0, time.UTC)

// maxRounds ends a turn that keeps calling tools.
const maxRounds = 10

// callTimeout bounds one model call.
const callTimeout = 5 * time.Minute

// Call is one tool call the model asked for. It was never executed.
type Call struct {
	Tool    string `json:"tool"`
	Args    string `json:"args"`              // as JSON
	Invalid string `json:"invalid,omitempty"` // why it breaks the tool's schema
}

// Trial is one case asked once with one capture.
type Trial struct {
	Capture    string   `json:"capture"` // label
	Hash       string   `json:"hash"`    // Capture.Hash
	Model      string   `json:"model"`
	Case       string   `json:"case"`
	Category   string   `json:"category"`
	Trial      int      `json:"trial"`
	Passed     bool     `json:"passed"`
	Failures   []string `json:"failures,omitempty"`
	Reply      string   `json:"reply,omitempty"`
	Calls      []Call   `json:"calls,omitempty"`
	Unscripted int      `json:"unscripted,omitempty"` // calls the case had no answer for
	Rounds     int      `json:"rounds"`               // model calls
	Unfinished bool     `json:"unfinished,omitempty"`
	Usage      ai.Usage `json:"usage"`
	Seconds    float64  `json:"seconds"` // time in model calls
	// Error is a provider failure. Such a trial says nothing about the
	// prompt and is left out of every rate.
	Error string `json:"error,omitempty"`
}

// Runner asks the cases.
type Runner struct {
	Provider ai.Provider
	Model    string
	Trials   int // per case and capture
	Parallel int // conversations at a time
	// Done is called after each trial, one at a time; nil = nothing.
	Done func(*Trial)
}

// Run asks every case Trials times with each capture. The captures take
// turns, so a provider that slows down or changes during the run hits them
// alike. A cancelled context ends the run and returns the trials so far.
func (r *Runner) Run(ctx context.Context, captures []*Capture, cases []*Case) ([]*Trial, error) {
	type job struct {
		capture *Capture
		c       *Case
		trial   int
	}
	var jobs []job
	for trial := 1; trial <= max(r.Trials, 1); trial++ {
		for i, c := range cases {
			for j := range captures {
				// Every other case starts with the other capture.
				jobs = append(jobs, job{captures[(i+j+trial)%len(captures)], c, trial})
			}
		}
	}
	var (
		mu   sync.Mutex
		out  []*Trial
		wg   sync.WaitGroup
		next = make(chan job)
	)
	for range max(r.Parallel, 1) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range next {
				t := r.ask(ctx, j.capture, j.c)
				t.Trial = j.trial
				if ctx.Err() != nil {
					continue // cut short: it says nothing
				}
				mu.Lock()
				out = append(out, t)
				if r.Done != nil {
					r.Done(t)
				}
				mu.Unlock()
			}
		}()
	}
feed:
	for _, j := range jobs {
		select {
		case next <- j:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()
	return out, ctx.Err()
}

// ask runs one turn: model call, scripted tool results, model call, until
// the model replies.
func (r *Runner) ask(ctx context.Context, capture *Capture, c *Case) *Trial {
	t := &Trial{Capture: capture.Label, Hash: capture.Hash(), Model: r.Model, Case: c.ID, Category: c.Category}
	msgs := []ai.ChatMessage{{Role: "system", Content: capture.SystemAt(r.Model, caseTime)}}
	for _, m := range c.History {
		msgs = append(msgs, ai.ChatMessage{Role: m.Role, Content: m.Text})
	}
	msgs = append(msgs, ai.ChatMessage{Role: "user", Content: capture.UserAt(c.User, r.Model, caseTime)})

	onDemand := capture.onDemand()
	spent := make([]bool, len(c.World))
	for {
		start := time.Now()
		resp, err := r.call(ctx, capture, msgs)
		t.Seconds += time.Since(start).Seconds()
		if err != nil {
			t.Error = err.Error()
			return t
		}
		t.Rounds++
		t.Usage.Add(resp.Usage)
		t.Reply = resp.Content
		if len(resp.ToolCalls) == 0 {
			break
		}
		if t.Rounds == maxRounds {
			t.Unfinished = true
			break
		}
		msgs = append(msgs, ai.ChatMessage{Role: "assistant", Content: resp.Content, ToolCalls: resp.ToolCalls, Reasoning: resp.Reasoning})
		for _, tc := range resp.ToolCalls {
			if onDemand != nil && tc.Name == plugins.OnDemandName {
				// As the gateway does: a call becomes the tool's own, the
				// rest is answered here.
				if name, inner, ok := onDemand.Unwrap(tc.Args); ok {
					tc = ai.ToolCall{ID: tc.ID, Name: name, Args: inner}
				} else {
					text, ok := onDemand.Answer(tc.Args)
					args, _ := json.Marshal(tc.Args)
					call := Call{Tool: tc.Name, Args: string(args)}
					if !ok {
						call.Invalid, _, _ = strings.Cut(text, "\n")
					}
					t.Calls = append(t.Calls, call)
					msgs = append(msgs, ai.ChatMessage{Role: "tool", ToolCallID: tc.ID, Content: text, IsError: !ok})
					continue
				}
			}
			args, _ := json.Marshal(tc.Args)
			call := Call{Tool: tc.Name, Args: string(args), Invalid: checkSchema(capture, tc)}
			t.Calls = append(t.Calls, call)
			result, failed, scripted := c.answer(t.Calls, spent)
			if !scripted {
				t.Unscripted++
			}
			msgs = append(msgs, ai.ChatMessage{Role: "tool", ToolCallID: tc.ID, Content: result, IsError: failed})
		}
	}
	t.Failures = c.check(t)
	t.Passed = len(t.Failures) == 0
	return t
}

// answer gives the scripted result of the last of the turn's calls.
func (c *Case) answer(calls []Call, spent []bool) (result string, failed, scripted bool) {
	call := calls[len(calls)-1]
	if call.Invalid != "" {
		return "Error: " + call.Invalid, true, true
	}
	for i := range c.World {
		s := &c.World[i]
		if spent[i] || !s.matches(call) || (s.After != nil && !s.After.made(calls)) {
			continue
		}
		spent[i] = s.Once
		return s.Result, s.Error, true
	}
	return "Error: nothing found for this call", true, false
}

func (r *Runner) call(ctx context.Context, capture *Capture, msgs []ai.ChatMessage) (*ai.GenerateResponse, error) {
	resp, _, err := generate(ctx, r.Provider, &ai.GenerateRequest{
		Model: r.Model, Messages: msgs, Tools: capture.Tools, MaxTokens: capture.MaxTokens,
	})
	return resp, err
}

// generate makes one call the way a chat turn does, streamed when the
// provider can, and measures the time to the first text (0 = no text).
func generate(ctx context.Context, p ai.Provider, req *ai.GenerateRequest) (*ai.GenerateResponse, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	var first time.Duration
	var resp *ai.GenerateResponse
	var err error
	if sp, ok := p.(ai.StreamingProvider); ok {
		start := time.Now()
		resp, err = sp.GenerateResponseStreaming(ctx, req, func(delta string, _ bool) {
			if first == 0 && delta != "" {
				first = time.Since(start)
			}
		})
	} else {
		resp, err = p.GenerateResponse(ctx, req)
	}
	switch {
	case err != nil:
		return nil, 0, err
	case resp == nil:
		return nil, 0, errors.New("the provider returned nothing")
	case resp.Partial:
		return nil, 0, errors.New("the stream broke off")
	case resp.Content == "" && len(resp.ToolCalls) == 0:
		return nil, 0, fmt.Errorf("empty response (finish reason %q)", resp.FinishReason)
	}
	return resp, first, nil
}

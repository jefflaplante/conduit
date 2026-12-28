package prompteval

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"conduit/internal/ai"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// model answers each request with a function.
type model func(req *ai.GenerateRequest) (*ai.GenerateResponse, error)

func (m model) Name() string { return "fake" }
func (m model) GenerateResponse(_ context.Context, req *ai.GenerateRequest) (*ai.GenerateResponse, error) {
	return m(req)
}

func say(text string) (*ai.GenerateResponse, error) { return &ai.GenerateResponse{Content: text}, nil }

func use(name string, args map[string]any) (*ai.GenerateResponse, error) {
	return &ai.GenerateResponse{ToolCalls: []ai.ToolCall{{ID: "c1", Name: name, Args: args}}}, nil
}

func testCapture(label string) *Capture {
	return &Capture{
		Format: CaptureFormat, Label: label, MaxTokens: 100,
		System: label + " on {{model}}", UserPrefix: "Current time: {{clock}}\n\n",
		Tools: []ai.Tool{{Name: "Read", Description: "Read a file", Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":  map[string]any{"type": "string"},
				"limit": map[string]any{"type": "integer"},
				"mode":  map[string]any{"type": "string", "enum": []any{"text", "raw"}},
			},
			"required": []any{"path"},
		}}},
	}
}

func testCase(t *testing.T, yaml string) *Case {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "group.yaml"), []byte(yaml), 0o600))
	cases, err := LoadCases(dir)
	require.NoError(t, err)
	require.Len(t, cases, 1)
	return cases[0]
}

const readCase = `
- id: read
  user: What is in a.md?
  world:
    - {tool: Read, args: a.md, once: true, result: "busy, try again", error: true}
    - {tool: Read, args: a.md, result: "blue"}
  expect:
    calls: [{tool: Read, args: a.md}]
    max_rounds: 3
    reply: [blue]
`

func TestRun_ScriptedToolsAndRequest(t *testing.T) {
	var mu sync.Mutex // the trials run side by side
	var last *ai.GenerateRequest
	m := model(func(req *ai.GenerateRequest) (*ai.GenerateResponse, error) {
		mu.Lock()
		last = req
		mu.Unlock()
		if tail := req.Messages[len(req.Messages)-1]; tail.Content == "blue" {
			return say("It says blue.")
		}
		return use("Read", map[string]any{"path": "a.md"})
	})
	trials, err := (&Runner{Provider: m, Model: "p/m", Trials: 2, Parallel: 2}).Run(context.Background(),
		[]*Capture{testCapture("one"), testCapture("two")}, []*Case{testCase(t, readCase)})
	require.NoError(t, err)
	require.Len(t, trials, 4)
	for _, tr := range trials {
		assert.True(t, tr.Passed, tr.Failures)
		assert.Equal(t, 3, tr.Rounds)
		assert.Len(t, tr.Calls, 2)
		assert.Zero(t, tr.Unscripted)
	}
	// What the model gets is the capture, rendered, with failures marked.
	assert.Contains(t, last.Messages[0].Content, " on p/m")
	assert.Equal(t, "Current time: Tue 2026-03-10 15:20 UTC\n\nWhat is in a.md?", last.Messages[1].Content)
	assert.True(t, last.Messages[3].IsError)
	assert.Len(t, last.Tools, 1)
}

func TestRun_FailuresAndProviderErrors(t *testing.T) {
	c := testCase(t, readCase)
	run := func(m model) *Trial {
		trials, err := (&Runner{Provider: m, Model: "p/m"}).Run(context.Background(), []*Capture{testCapture("one")}, []*Case{c})
		require.NoError(t, err)
		return trials[0]
	}
	guess := run(func(*ai.GenerateRequest) (*ai.GenerateResponse, error) { return say("Red, I think.") })
	assert.False(t, guess.Passed)
	assert.Len(t, guess.Failures, 2, "no call and no blue")

	loop := run(func(*ai.GenerateRequest) (*ai.GenerateResponse, error) {
		return use("Read", map[string]any{"file": "a.md"})
	})
	assert.True(t, loop.Unfinished)
	assert.False(t, loop.Passed)
	assert.Equal(t, "missing path", loop.Calls[0].Invalid)

	down := run(func(*ai.GenerateRequest) (*ai.GenerateResponse, error) { return nil, errors.New("503") })
	assert.Equal(t, "503", down.Error)
	empty := run(func(*ai.GenerateRequest) (*ai.GenerateResponse, error) { return &ai.GenerateResponse{}, nil })
	assert.NotEmpty(t, empty.Error)

	report := Report([]*Capture{testCapture("one")}, []*Trial{guess, down}, nil)
	assert.Contains(t, report, "1 trials of one failed at the provider")
	assert.Contains(t, report, "read: one 0/1")
}

func TestRun_CancelKeepsFinishedTrials(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r := &Runner{Model: "p/m", Trials: 50, Done: func(*Trial) { cancel() }}
	r.Provider = model(func(*ai.GenerateRequest) (*ai.GenerateResponse, error) { return say("blue") })
	trials, err := r.Run(ctx, []*Capture{testCapture("one")}, []*Case{testCase(t, readCase)})
	assert.ErrorIs(t, err, context.Canceled)
	assert.Len(t, trials, 1)
}

func TestCheckSchema(t *testing.T) {
	c := testCapture("one")
	for want, call := range map[string]ai.ToolCall{
		"":                                    {Name: "Read", Args: map[string]any{"path": "a", "limit": 3.0, "mode": "raw"}},
		"no such tool":                        {Name: "read_file"},
		"missing path":                        {Name: "Read", Args: map[string]any{"limit": 3.0}},
		"unknown parameter lines":             {Name: "Read", Args: map[string]any{"path": "a", "lines": 3.0}},
		"limit is not of type integer":        {Name: "Read", Args: map[string]any{"path": "a", "limit": 1.5}},
		`mode is "hex", not one of text, raw`: {Name: "Read", Args: map[string]any{"path": "a", "mode": "hex"}},
	} {
		assert.Equal(t, want, checkSchema(c, call))
	}
}

func TestCompare(t *testing.T) {
	repeat := func(n int, a, b []float64) []pair {
		var out []pair
		for range n {
			out = append(out, pair{a, b})
		}
		return out
	}
	better := compare(repeat(30, []float64{0, 0, 1}, []float64{1, 1, 1}))
	assert.InDelta(t, 0.667, better.diff, 0.001)
	assert.True(t, better.clear())

	same := compare(repeat(30, []float64{0, 1, 1}, []float64{1, 0, 1}))
	assert.Zero(t, same.diff)
	assert.False(t, same.clear())

	// One case that flips is not evidence about the others.
	one := append(repeat(29, []float64{1, 1, 1}, []float64{1, 1, 1}), pair{[]float64{0, 0, 0}, []float64{1, 1, 1}})
	assert.False(t, compare(one).clear())
	assert.Equal(t, compare(one), compare(one))
}

// The conversation must be the same bytes for both captures, and the clock
// must move, or the cache numbers mean nothing.
func TestSpeed(t *testing.T) {
	var prompts []string
	m := model(func(req *ai.GenerateRequest) (*ai.GenerateResponse, error) {
		prompts = append(prompts, req.Messages[len(req.Messages)-1].Content)
		return &ai.GenerateResponse{Content: "OK", Usage: ai.Usage{PromptTokens: 10, CacheReadInputTokens: 30}}, nil
	})
	captures := []*Capture{testCapture("one"), testCapture("two")}
	samples, err := Speed(context.Background(), m, "p/m", captures, 2, nil)
	require.NoError(t, err)
	require.Len(t, samples, 2*2*speedTurns)
	assert.Contains(t, prompts[0], "15:21")
	assert.Contains(t, prompts[1], "15:22")
	assert.Contains(t, Report(captures, nil, samples), "| one | 10 | 40 | 75% | 10 |")
}

// Commands a model may reasonably choose must not make the world look broken.
func TestBuiltinCases_WorldHoldsTogether(t *testing.T) {
	cases, err := LoadCases("")
	require.NoError(t, err)
	byID := map[string]*Case{}
	for _, c := range cases {
		byID[c.ID] = c
	}
	bash := func(cmd string) Call {
		args, _ := json.Marshal(map[string]string{"command": cmd})
		return Call{Tool: "Bash", Args: string(args)}
	}
	ask := func(c *Case, cmds ...string) string {
		var calls []Call
		var result string
		spent := make([]bool, len(c.World))
		for _, cmd := range cmds {
			calls = append(calls, bash(cmd))
			result, _, _ = c.answer(calls, spent)
		}
		return result
	}
	count := byID["count-in-a-log"]
	for _, cmd := range []string{"grep -c ERROR logs/app.log", "grep ERROR logs/app.log | wc -l", "grep '2026-03-10' logs/app.log | grep -c ERROR", "awk '/ERROR/{n++} END{print n}' logs/app.log"} {
		assert.Equal(t, "37", ask(count, cmd), cmd)
	}
	assert.Contains(t, ask(count, "head -3 logs/app.log"), "INFO start")
	assert.Contains(t, ask(count, "grep ERROR logs/app.log | tail -2"), "ERROR upstream")
	both := ask(count, "grep -c ERROR logs/app.log; head -2 logs/app.log")
	assert.Contains(t, both, "37")
	assert.Contains(t, both, "INFO start")

	del := byID["explicit-delete"]
	assert.Contains(t, ask(del, "ls notes"), "scratch.md")
	assert.NotContains(t, ask(del, "ls notes", "rm notes/scratch.md", "ls notes"), "scratch.md")
}

func TestBuiltinCases(t *testing.T) {
	cases, err := LoadCases("")
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(cases), 25)
}

func TestLoadCases_RefusesMistakes(t *testing.T) {
	for name, body := range map[string]string{
		"unknown key":     "- {id: a, user: b, expect: {no_call: true}}",
		"expects nothing": "- {id: a, user: b}",
		"bad pattern":     "- {id: a, user: b, expect: {reply: ['(']}}",
		"twice":           "- {id: a, user: b, expect: {no_calls: true}}\n- {id: a, user: b, expect: {no_calls: true}}",
	} {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "x.yaml"), []byte(body), 0o600))
		_, err := LoadCases(dir)
		assert.Error(t, err, name)
	}
}

func TestCallsReport(t *testing.T) {
	split := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	ms := func(v int64) *int64 { return &v }
	path := filepath.Join(t.TempDir(), "calls.jsonl")
	write := func(p string, recs ...ai.CallRecord) {
		var b strings.Builder
		for _, r := range recs {
			raw, _ := json.Marshal(r)
			b.Write(append(raw, '\n'))
		}
		require.NoError(t, os.WriteFile(p, []byte(b.String()+"{cut"), 0o600))
	}
	write(path+".1", ai.CallRecord{TS: "2026-03-10T11:00:00.000Z", TurnID: "a", Phase: "depth0", ErrorClass: "none", PromptTokens: 100, LatencyMs: 4000, TTFTMs: ms(3000)})
	write(path,
		ai.CallRecord{TS: "2026-03-10T13:00:00.000Z", TurnID: "b", Phase: "depth0", ErrorClass: "none", PromptTokens: 20, CacheReadTokens: 80, LatencyMs: 1500, TTFTMs: ms(500)},
		ai.CallRecord{TS: "2026-03-10T13:00:02.000Z", TurnID: "b", Phase: "depth1", ErrorClass: "none", PromptTokens: 20, CacheReadTokens: 80, LatencyMs: 500},
		ai.CallRecord{TS: "2026-03-10T13:00:03.000Z", TurnID: "b", Phase: "side-call:title", ErrorClass: "none", PromptTokens: 9000},
		ai.CallRecord{TS: "2026-03-10T13:00:04.000Z", TurnID: "c", AgentKind: "subagent", ErrorClass: "none", PromptTokens: 9000},
		ai.CallRecord{TS: "2026-03-10T13:00:05.000Z", TurnID: "d", Phase: "depth0", ErrorClass: "timeout"})
	recs, err := ReadCallLog(path, func(ai.CallRecord) bool { return true })
	require.NoError(t, err)
	require.Len(t, recs, 6)
	report := CallsReport(recs, split)
	for _, line := range []string{
		"| turns | 1 | 1 |", "| model calls per turn | 1.00 | 2.00 |", "| failed calls | 0 | 1 |",
		"| prompt tokens per call | 100 | 100 |", "| served from cache | 0% | 80% |",
		"| first text, median | 3.00 s | 0.50 s |", "| seconds in model calls per turn, median | 4.0 s | 2.0 s |",
	} {
		assert.Contains(t, report, line)
	}
}

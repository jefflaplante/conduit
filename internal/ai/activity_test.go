package ai

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"conduit/internal/activity"
	"conduit/internal/config"
)

// A call through the router is live while it runs (slot, prompt, thinking,
// tool arguments) and its final speed is the server's own. The call log is
// off: the live record must not depend on it.
func TestRouterReportsActivity(t *testing.T) {
	step := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set(omlxRequestIDHeader, "chatcmpl-1")
		say := func(s string) { fmt.Fprintf(w, "data: %s\n\n", s); w.(http.Flusher).Flush() }
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-step
		say(`{"choices":[{"delta":{"reasoning_content":"thinking about it"}}]}`)
		<-step
		say(`{"choices":[{"delta":{"content":"Hello there"}}]}`)
		say(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"Read","arguments":"{\"path\":\"x\"}"}}]}}]}`)
		<-step
		say(`{"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":100,"completion_tokens":40,"prompt_tokens_details":{"cached_tokens":60},"generation_tokens_per_second":33.5,"prompt_tokens_per_second":812.0,"time_to_first_token":0.4}}`)
		say(`[DONE]`)
	}))
	defer srv.Close()

	name := "act-" + strings.ToLower(t.Name())
	r, err := NewRouter(config.AIConfig{DefaultProvider: name, Providers: []config.ProviderConfig{
		{Name: name, Type: "openai", BaseURL: srv.URL, APIKey: "k", Model: "m1"},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := r.getProvider(name)
	find := func(want activity.Stage, thinking bool) activity.CallView {
		t.Helper()
		var last activity.CallView
		for i := 0; i < 500; i++ {
			for _, c := range activity.Default().Calls() {
				if c.Provider == name {
					if last = c; c.Stage == want && c.Thinking == thinking && c.RequestID != "" {
						return c
					}
				}
			}
			time.Sleep(2 * time.Millisecond)
		}
		t.Fatalf("no call in stage %s thinking %v, last %+v", want, thinking, last)
		return last
	}
	ctx, turn := activity.Default().StartTurn(context.Background(), name, "tui_x")
	done := make(chan error, 1)
	var resp *GenerateResponse
	go func() {
		var err error
		st := &streamTracker{onDelta: func(string, bool) {}}
		resp, _, _, err = r.callWithRecovery(ctx, providerRoute{name: name, provider: p}, &GenerateRequest{MaxTokens: 10, Messages: []ChatMessage{{Role: "user", Content: "hi"}}}, recoveryOpts{phase: "t", stream: st})
		done <- err
	}()
	if c := find(activity.StageReading, false); c.Model != "m1" || c.Session != "tui_x" || c.RequestID != "chatcmpl-1" {
		t.Fatalf("%+v", c)
	}
	step <- struct{}{}
	find(activity.StageWriting, true)
	step <- struct{}{}
	c := find(activity.StageWriting, false)
	step <- struct{}{}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if c.OutputTokens == 0 || resp.Timing.GenerationTokensPerSecond != 33.5 {
		t.Fatalf("%+v %+v", c, resp.Timing)
	}
	s := turn.End()
	if s.Calls != 1 || s.PromptTokens != 40 || s.CachedTokens != 60 || s.OutputTokens != 40 || s.TokensPerSecond < 33.4 || s.TokensPerSecond > 33.6 {
		t.Fatalf("%+v", s)
	}
	for _, c := range activity.Default().Calls() {
		if c.Provider == name {
			t.Fatal("call still live")
		}
	}
}

func TestAnthropicStreamActivity(t *testing.T) {
	sse := `data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking"}}
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hm"}}
`
	tr := activity.New(nil)
	c := tr.Begin(context.Background(), "p", "m", "")
	c.Sent()
	a := &AnthropicProvider{}
	if _, err := a.readSSEStream(strings.NewReader(sse), nil, c); err != nil {
		t.Fatal(err)
	}
	if v := tr.Calls()[0]; v.Stage != activity.StageWriting || !v.Thinking {
		t.Fatalf("%+v", v)
	}
	sse = `data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hello, Acme"}}
data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"a","name":"Read"}}
data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"x\"}"}}
`
	if _, err := a.readSSEStream(strings.NewReader(sse), nil, c); err != nil {
		t.Fatal(err)
	}
	if v := tr.Calls()[0]; v.Thinking || v.OutputTokens != 7 { // 27 bytes
		t.Fatalf("%+v", v)
	}
}

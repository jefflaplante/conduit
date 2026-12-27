package ai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"conduit/internal/config"
)

// reasoningServer replies with the given bodies in turn and keeps the requests.
func reasoningServer(t *testing.T, bodies ...string) (*httptest.Server, *[]map[string]interface{}) {
	t.Helper()
	var got []map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var m map[string]interface{}
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Errorf("request body: %v", err)
		}
		got = append(got, m)
		_, _ = io.WriteString(w, bodies[min(len(got), len(bodies))-1])
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

func reasoningProvider(t *testing.T, name, url string, th *config.ThinkingConfig) *OpenAIProvider {
	t.Helper()
	p, err := NewOpenAIProvider(config.ProviderConfig{Name: name, BaseURL: url, Model: "m", Thinking: th})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

const rawArgs = `{"path":"b <x>","limit":2,"a":true}`

func toolCallBody(field string) string {
	args, _ := json.Marshal(rawArgs)
	return `{"choices":[{"finish_reason":"tool_calls","message":{"content":null,"` + field + `":"Read it first.",` +
		`"tool_calls":[{"id":"c1","type":"function","function":{"name":"Read","arguments":` + string(args) + `}}]}}]}`
}

func toolCallStream(field string) string {
	a1, _ := json.Marshal(rawArgs[:9])
	a2, _ := json.Marshal(rawArgs[9:])
	return strings.Join([]string{
		`data: {"choices":[{"delta":{"role":"assistant","` + field + `":"Read it"}}]}`,
		`data: {"choices":[{"delta":{"` + field + `":" first."}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"Read","arguments":` + string(a1) + `}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":` + string(a2) + `}}]},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`, ``,
	}, "\n\n")
}

// The thinking and the exact arguments of a tool call go back to the server
// that sent them, in the field they came in, streamed or not; the user never
// gets the thinking.
func TestReasoning_GoesBackToItsServer(t *testing.T) {
	for _, field := range []string{"reasoning_content", "reasoning"} {
		for _, stream := range []bool{false, true} {
			body := toolCallBody(field)
			if stream {
				body = toolCallStream(field)
			}
			srv, got := reasoningServer(t, body)
			p := reasoningProvider(t, "omlx", srv.URL, nil)

			req := &GenerateRequest{Messages: []ChatMessage{{Role: "user", Content: "hi"}}}
			var resp *GenerateResponse
			var err error
			shown := ""
			if stream {
				resp, err = p.GenerateResponseStreaming(context.Background(), req, func(d string, _ bool) { shown += d })
			} else {
				resp, err = p.GenerateResponse(context.Background(), req)
			}
			if err != nil {
				t.Fatal(err)
			}
			if shown != "" || resp.Content != "" {
				t.Errorf("%s stream=%v: thinking reached the reply: %q %q", field, stream, shown, resp.Content)
			}
			if b, _ := json.Marshal(resp); strings.Contains(string(b), "Read it first") {
				t.Errorf("thinking is serialized: %s", b)
			}
			req.Messages = append(req.Messages,
				ChatMessage{Role: "assistant", Content: resp.Content, ToolCalls: resp.ToolCalls, Reasoning: resp.Reasoning},
				ChatMessage{Role: "tool", ToolCallID: "c1", Content: "ok"})
			if _, err := p.GenerateResponse(context.Background(), req); err != nil && !stream {
				t.Fatal(err)
			}
			msg := (*got)[1]["messages"].([]interface{})[1].(map[string]interface{})
			if msg[field] != "Read it first." {
				t.Errorf("%s stream=%v: sent back %v", field, stream, msg)
			}
			fn := msg["tool_calls"].([]interface{})[0].(map[string]interface{})["function"].(map[string]interface{})
			if fn["arguments"] != rawArgs {
				t.Errorf("arguments changed on the way back: %v", fn["arguments"])
			}
		}
	}
}

func TestReasoning_NotSent(t *testing.T) {
	off := false
	r := &Reasoning{Text: "secret plan", Field: "reasoning_content", Provider: "omlx"}
	for name, p := range map[string]*OpenAIProvider{
		"another provider": {name: "openai"},
		"switched off":     {name: "omlx", thinking: &config.ThinkingConfig{SendBack: &off}},
	} {
		out := p.convertMessagesToOpenAI([]ChatMessage{{Role: "assistant", Content: "x", Reasoning: r}})
		if _, has := out[0]["reasoning_content"]; has {
			t.Errorf("%s: thinking was sent", name)
		}
	}
}

func TestToolCall_ArgumentsJSON(t *testing.T) {
	for _, tc := range []struct {
		call ToolCall
		want string
	}{
		{ToolCall{}, "{}"},
		{ToolCall{Args: map[string]interface{}{"b": 1, "a": 2}}, `{"a":2,"b":1}`},
		{ToolCall{Args: map[string]interface{}{"b": 1, "a": 2}, RawArgs: `{"b":1,"a":2}`}, `{"b":1,"a":2}`},
	} {
		if got := tc.call.argumentsJSON(); got != tc.want {
			t.Errorf("got %s, want %s", got, tc.want)
		}
	}
}

func TestReasoning_CountsTowardContext(t *testing.T) {
	m := ChatMessage{Role: "assistant", Content: "x"}
	base := estimateChatMessageChars(m)
	m.Reasoning = &Reasoning{Text: strings.Repeat("t", 500)}
	if got := estimateChatMessageChars(m) - base; got != 500 {
		t.Errorf("thinking counted as %d chars, want 500", got)
	}
}

func TestOMLXThinking(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  config.ThinkingConfig
		want map[string]interface{}
	}{
		"off": {config.ThinkingConfig{Type: "disabled"}, map[string]interface{}{
			"max_tokens": 100, "thinking_budget": 0, "chat_template_kwargs": map[string]interface{}{"enable_thinking": false}}},
		"budget": {config.ThinkingConfig{Type: "enabled", BudgetTokens: 50}, map[string]interface{}{
			"max_tokens": 150, "thinking_budget": 50, "chat_template_kwargs": map[string]interface{}{"enable_thinking": true}}},
		"effort only": {config.ThinkingConfig{Effort: "high"}, map[string]interface{}{
			"max_tokens": 100, "reasoning_effort": "high"}},
	} {
		tc.cfg.Style = config.ThinkingStyleOMLX
		got := map[string]interface{}{"max_tokens": 100}
		(&OpenAIProvider{thinking: &tc.cfg}).applyThinking(got, 100)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}

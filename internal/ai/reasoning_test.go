package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"conduit/internal/config"
)

// chatServer answers each request with the next body and keeps the requests.
func chatServer(t *testing.T, cfg config.ProviderConfig, bodies ...string) (*OpenAIProvider, *[]map[string]interface{}) {
	t.Helper()
	var got []map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]interface{}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		_, _ = io.WriteString(w, bodies[len(got)])
		got = append(got, req)
	}))
	t.Cleanup(srv.Close)
	cfg.Name, cfg.BaseURL = "studio", srv.URL+"/v1"
	p, err := NewOpenAIProvider(cfg)
	require.NoError(t, err)
	return p, &got
}

func sse(deltas ...string) string {
	var b strings.Builder
	for _, d := range deltas {
		fmt.Fprintf(&b, "data: {\"choices\":[{\"delta\":%s}]}\n\n", d)
	}
	return b.String() + "data: [DONE]\n\n"
}

const listCall = `"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"Bash","arguments":"{\"command\": \"ls\", \"b\": 1, \"a\": 2}"}}]`

// Whatever form a server sends thinking in, the next round of the tool loop
// gets it back in that form, with the tool arguments byte for byte.
func TestReasoningRoundTrip(t *testing.T) {
	for name, tc := range map[string]struct {
		stream []string
		whole  string
		want   map[string]interface{}
	}{
		"reasoning_content": {
			stream: []string{`{"reasoning_content":"look "}`, `{"reasoning_content":"first"}`, `{"content":"Checking."}`, "{" + listCall + "}"},
			whole:  `{"reasoning_content":"look first","content":"Checking.",` + listCall + `}`,
			want:   map[string]interface{}{"reasoning_content": "look first", "content": "Checking."},
		},
		"reasoning": {
			stream: []string{`{"reasoning":"look first"}`, `{"content":"Checking."}`, "{" + listCall + "}"},
			whole:  `{"reasoning":"look first","content":"Checking.",` + listCall + `}`,
			want:   map[string]interface{}{"reasoning": "look first", "content": "Checking."},
		},
		"inline": {
			stream: []string{`{"content":"\n<thi"}`, `{"content":"nk>look first</th"}`, `{"content":"ink>\n\nChecking."}`, "{" + listCall + "}"},
			whole:  `{"content":"<think>look first</think>\n\nChecking.",` + listCall + `}`,
			want:   map[string]interface{}{"content": "<think>look first</think>\n\nChecking."},
		},
		"chunks": {
			stream: []string{
				`{"content":[{"type":"thinking","thinking":[{"type":"text","text":"look "}]}]}`,
				`{"content":[{"type":"thinking","thinking":[{"type":"text","text":"first"}]},{"type":"text","text":"Check"}]}`,
				`{"content":"ing."}`, "{" + listCall + "}",
			},
			whole: `{"content":[{"type":"thinking","thinking":[{"type":"text","text":"look first"}]},{"type":"text","text":"Checking."}],` + listCall + `}`,
			want: map[string]interface{}{"content": []interface{}{
				map[string]interface{}{"type": "thinking", "thinking": []interface{}{map[string]interface{}{"type": "text", "text": "look first"}}},
				map[string]interface{}{"type": "text", "text": "Checking."},
			}},
		},
	} {
		for _, stream := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s stream=%v", name, stream), func(t *testing.T) {
				first := `{"choices":[{"message":` + tc.whole + `}]}`
				if stream {
					first = sse(tc.stream...)
				}
				done := `{"choices":[{"message":{"content":"done"}}]}`
				p, got := chatServer(t, config.ProviderConfig{Model: "m"}, first, done, done, done)
				var resp *GenerateResponse
				var err error
				req := &GenerateRequest{Messages: []ChatMessage{{Role: "user", Content: "list"}}}
				if stream {
					var shown strings.Builder
					resp, err = p.GenerateResponseStreaming(context.Background(), req, func(s string, _ bool) { shown.WriteString(s) })
					assert.Equal(t, "Checking.", shown.String(), "thinking is never shown as the answer")
				} else {
					resp, err = p.GenerateResponse(context.Background(), req)
				}
				require.NoError(t, err)
				assert.Equal(t, "Checking.", resp.Content)
				require.NotNil(t, resp.Reasoning)
				assert.Equal(t, "look first", resp.Reasoning.Text)

				reply := ChatMessage{Role: "assistant", Content: resp.Content, ToolCalls: resp.ToolCalls, Reasoning: resp.Reasoning}
				next := &GenerateRequest{Messages: []ChatMessage{{Role: "user", Content: "list"}, reply, {Role: "tool", ToolCallID: "c1", Content: "a.md"}}}
				_, err = p.GenerateResponse(context.Background(), next)
				require.NoError(t, err)
				sent := (*got)[1]["messages"].([]interface{})[1].(map[string]interface{})
				for k, v := range tc.want {
					assert.Equal(t, v, sent[k], k)
				}
				call := sent["tool_calls"].([]interface{})[0].(map[string]interface{})["function"].(map[string]interface{})
				assert.Equal(t, `{"command": "ls", "b": 1, "a": 2}`, call["arguments"])

				// Another model never sees it, nor stale arguments.
				next.Model = "other"
				reply.ToolCalls[0].Args["command"] = "pwd"
				_, err = p.GenerateResponse(context.Background(), next)
				require.NoError(t, err)
				sent = (*got)[2]["messages"].([]interface{})[1].(map[string]interface{})
				assert.Equal(t, "Checking.", sent["content"])
				assert.NotContains(t, sent, "reasoning_content")
				assert.NotContains(t, sent, "reasoning")
				call = sent["tool_calls"].([]interface{})[0].(map[string]interface{})["function"].(map[string]interface{})
				assert.Contains(t, call["arguments"], "pwd")
			})
		}
	}
}

func TestThinkFilter(t *testing.T) {
	for in, want := range map[string][2]string{
		"plain answer":                    {"", "plain answer"},
		"  indented":                      {"", "  indented"},
		"<":                               {"", "<"},
		"<b>bold</b>":                     {"", "<b>bold</b>"},
		"The <think>tag</think> is kept.": {"", "The <think>tag</think> is kept."},
		"<think>a < b</think>yes":         {"a < b", "yes"},
		"<think></think>\n\nyes":          {"", "yes"},
		"<think>never closed":             {"never closed", ""},
		"<think>a</think>b</think>c":      {"a", "b</think>c"},
	} {
		// Every way to cut the text into pieces gives the same result.
		for size := 1; size <= len(in); size++ {
			var f thinkFilter
			var thought, answer string
			for i := 0; i < len(in); i += size {
				th, an := f.feed(in[i:min(i+size, len(in))])
				thought, answer = thought+th, answer+an
			}
			answer += f.flush()
			if in == "<think></think>\n\nyes" {
				answer = strings.TrimLeft(answer, "\n") // blank lines may arrive later
			}
			assert.Equal(t, want, [2]string{thought, answer}, "%q in pieces of %d", in, size)
		}
	}
}

// A finished tool call comes as one line from oMLX, however large.
func TestOpenAIStreamLargeToolCall(t *testing.T) {
	args, _ := json.Marshal(`{"content":"` + strings.Repeat("x", 200<<10) + `"}`)
	p, _ := chatServer(t, config.ProviderConfig{Model: "m"},
		sse(`{"tool_calls":[{"index":0,"id":"c1","function":{"name":"Write","arguments":`+string(args)+`}}]}`))
	resp, err := p.GenerateResponseStreaming(context.Background(), &GenerateRequest{}, nil)
	require.NoError(t, err)
	require.Len(t, resp.ToolCalls, 1)
	assert.Len(t, resp.ToolCalls[0].Args["content"], 200<<10)
}

func TestThinkingStyle(t *testing.T) {
	for url, want := range map[string]string{
		"http://localhost:8000/v1":      thinkingStyleOMLX,
		"http://192.168.1.20:8000/v1":   thinkingStyleOMLX,
		"http://100.100.1.2:8000/v1":    thinkingStyleOMLX,
		"http://studio.local:8000/v1":   thinkingStyleOMLX,
		"http://studio:8000/v1":         thinkingStyleOMLX,
		"https://api.z.ai/api/paas/v4":  thinkingStyleZAI,
		"https://models.example.com/v1": thinkingStyleZAI,
		"https://203.0.113.7/v1":        thinkingStyleZAI,
	} {
		assert.Equal(t, want, thinkingStyle("", url), url)
		assert.Equal(t, "zai", thinkingStyle("zai", url), url)
	}
}

func TestApplyThinkingSelfHosted(t *testing.T) {
	apply := func(c config.ThinkingConfig) map[string]interface{} {
		p := &OpenAIProvider{baseURL: "http://localhost:8000/v1", thinking: &c}
		req := map[string]interface{}{"max_tokens": 1000}
		p.applyThinking(req, 1000)
		return req
	}
	assert.Equal(t, map[string]interface{}{
		"max_tokens": 1000, "thinking_budget": 0, "chat_template_kwargs": map[string]interface{}{"enable_thinking": false},
	}, apply(config.ThinkingConfig{Type: "disabled", Effort: "low"}))
	assert.Equal(t, map[string]interface{}{
		"max_tokens": 3000, "thinking_budget": 2000, "reasoning_effort": "low",
		"chat_template_kwargs": map[string]interface{}{"enable_thinking": true},
	}, apply(config.ThinkingConfig{Type: "enabled", BudgetTokens: 2000, Effort: "low"}))
	assert.Equal(t, map[string]interface{}{"max_tokens": 1000, "reasoning_effort": "low"},
		apply(config.ThinkingConfig{Effort: "low"}))
}

func TestReasoningSwitchedOffAndEmptyArguments(t *testing.T) {
	off := false
	p := &OpenAIProvider{name: "studio", thinking: &config.ThinkingConfig{SendBack: &off}}
	out := p.convertMessagesToOpenAI([]ChatMessage{{
		Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Name: "Probe", RawArgs: "null"}},
		Reasoning: &Reasoning{Text: "plan", Form: reasoningContentField, Provider: "studio", Model: "m"},
	}}, "m")
	assert.NotContains(t, out[0], "reasoning_content")
	call := out[0]["tool_calls"].([]map[string]interface{})[0]["function"].(map[string]interface{})
	assert.Equal(t, "{}", call["arguments"])
}

func TestStepThinkingBudget(t *testing.T) {
	p := &OpenAIProvider{baseURL: "http://localhost:8000/v1", thinking: &config.ThinkingConfig{Type: "enabled", BudgetTokens: 4096, StepBudgetTokens: 512}}
	user, ok, bad := ChatMessage{Role: "user"}, ChatMessage{Role: "tool"}, ChatMessage{Role: "tool", IsError: true}
	for name, c := range map[string]struct {
		msgs []ChatMessage
		want int
	}{
		"new request":   {[]ChatMessage{user}, 4096},
		"results":       {[]ChatMessage{user, ok, ok}, 512},
		"one failed":    {[]ChatMessage{user, bad, ok}, 4096},
		"gateway check": {[]ChatMessage{user, ok, user}, 4096},
	} {
		req := map[string]interface{}{}
		p.thinkingFor(&GenerateRequest{Messages: c.msgs}).applyThinking(req, 1000)
		if req["thinking_budget"] != c.want || req["max_tokens"] != 1000+c.want {
			t.Errorf("%s: %v", name, req)
		}
	}
	if p.thinking.BudgetTokens != 4096 {
		t.Error("the provider's own setting changed")
	}
}

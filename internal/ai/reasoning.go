package ai

// reasoning.go keeps what a model thought before a tool call and hands it
// back with the tool results. Reasoning models served through the
// OpenAI-compatible API (GLM, Qwen, Mistral, DeepSeek) are trained to see it
// there: without it every round of a tool loop starts from nothing, and on a
// self-hosted server the prompt cache ends at the last assistant message
// instead of covering it.
//
// It lives in memory for the turn only. Stored history is text.

import (
	"encoding/json"
	"net"
	"net/url"
	"reflect"
	"strings"
)

// Reasoning is a model's thinking as the provider delivered it.
type Reasoning struct {
	Text string
	// Form is how it arrived, and how it is sent back.
	Form reasoningForm
	// Provider and Model produced it. No other model is ever sent it: a
	// turn can change models, and strict APIs reject fields they do not know.
	Provider, Model string
}

type reasoningForm string

const (
	reasoningContentField reasoningForm = "reasoning_content" // z.ai, DeepSeek, oMLX, llama.cpp
	reasoningField        reasoningForm = "reasoning"         // current vLLM, Ollama
	reasoningChunks       reasoningForm = "chunks"            // Mistral: a typed part of the content list
	reasoningInline       reasoningForm = "inline"            // <think> text the server left in the content
)

// attachReasoning puts msg's reasoning on its outgoing form, when this
// provider and model produced it.
func (o *OpenAIProvider) attachReasoning(out map[string]interface{}, msg ChatMessage, model string) {
	r := msg.Reasoning
	if r == nil || r.Text == "" || msg.Role != "assistant" || r.Provider != o.name || r.Model != model {
		return
	}
	if t := o.thinking; t != nil && t.SendBack != nil && !*t.SendBack {
		return
	}
	switch r.Form {
	case reasoningContentField, reasoningField:
		out[string(r.Form)] = r.Text
	case reasoningInline:
		out["content"] = thinkOpen + r.Text + thinkClose + "\n\n" + msg.Content
	case reasoningChunks:
		parts := []interface{}{map[string]interface{}{
			"type":     "thinking",
			"thinking": []interface{}{map[string]interface{}{"type": "text", "text": r.Text}},
		}}
		if msg.Content != "" {
			parts = append(parts, map[string]interface{}{"type": "text", "text": msg.Content})
		}
		out["content"] = parts
	}
}

// reasoningCollector separates thinking from the answer while a response is
// read. m is a `message` or a streamed `delta`.
type reasoningCollector struct {
	text strings.Builder
	form reasoningForm
	tags thinkFilter
}

// read returns the answer text of m and keeps its thinking.
func (c *reasoningCollector) read(m map[string]interface{}) string {
	// A server in transition may send both names with the same text.
	for _, form := range []reasoningForm{reasoningContentField, reasoningField} {
		if s, ok := m[string(form)].(string); ok && s != "" {
			c.add(s, form)
			break
		}
	}
	switch content := m["content"].(type) {
	case string:
		return c.answer(content)
	case []interface{}:
		var answer strings.Builder
		for _, raw := range content {
			part, _ := raw.(map[string]interface{})
			if part["type"] == "thinking" {
				c.add(partText(part["thinking"]), reasoningChunks)
			} else {
				answer.WriteString(partText(raw))
			}
		}
		return c.answer(answer.String())
	}
	return ""
}

// answer filters <think> text out of content.
func (c *reasoningCollector) answer(content string) string {
	thought, answer := c.tags.feed(content)
	c.add(thought, reasoningInline)
	return answer
}

// finish returns answer text still held back.
func (c *reasoningCollector) finish() string { return c.tags.flush() }

func (c *reasoningCollector) add(s string, form reasoningForm) {
	if s == "" {
		return
	}
	if c.form == "" {
		c.form = form
	}
	c.text.WriteString(s)
}

func (c *reasoningCollector) result(provider, model string) *Reasoning {
	if c.text.Len() == 0 {
		return nil
	}
	return &Reasoning{Text: c.text.String(), Form: c.form, Provider: provider, Model: model}
}

// partText reads a string, a {"text": ...} part or a list of them.
func partText(v interface{}) string {
	switch v := v.(type) {
	case string:
		return v
	case map[string]interface{}:
		s, _ := v["text"].(string)
		return s
	case []interface{}:
		var b strings.Builder
		for _, part := range v {
			b.WriteString(partText(part))
		}
		return b.String()
	}
	return ""
}

const (
	thinkOpen  = "<think>"
	thinkClose = "</think>"
)

// thinkFilter takes a <think> block off the start of an answer, for a server
// that does not separate thinking itself. A tag anywhere else is the answer
// talking about tags and stays.
type thinkFilter struct {
	state int    // thinkStart, thinkInside, thinkAnswer
	held  string // text that may be the start of a tag
}

const (
	thinkStart = iota
	thinkInside
	thinkAnswer
)

func (f *thinkFilter) feed(s string) (thought, answer string) {
	if f.state == thinkAnswer || s == "" {
		return "", s
	}
	s = f.held + s
	f.held = ""
	if f.state == thinkStart {
		trimmed := strings.TrimLeft(s, " \t\r\n")
		switch {
		case strings.HasPrefix(trimmed, thinkOpen):
			f.state = thinkInside
			s = trimmed[len(thinkOpen):]
		case strings.HasPrefix(thinkOpen, trimmed):
			f.held = s // nothing yet, or part of the tag
			return "", ""
		default:
			f.state = thinkAnswer
			return "", s
		}
	}
	if thought, answer, ok := strings.Cut(s, thinkClose); ok {
		f.state = thinkAnswer
		return thought, strings.TrimLeft(answer, "\r\n")
	}
	// Keep back a tail that may be the start of the closing tag.
	for n := min(len(thinkClose)-1, len(s)); n > 0; n-- {
		if strings.HasSuffix(s, thinkClose[:n]) {
			f.held = s[len(s)-n:]
			return s[:len(s)-n], ""
		}
	}
	return s, ""
}

func (f *thinkFilter) flush() string {
	held := f.held
	f.held = ""
	if f.state == thinkInside {
		return "" // an unfinished block is not an answer
	}
	return held
}

// toolArguments is a call's arguments as JSON: the model's own text while it
// still means the same, so the server's cached tokens match, else encoded
// again.
func toolArguments(tc ToolCall) string {
	if tc.Args == nil {
		return "{}" // not "null": chat templates iterate over the object
	}
	if tc.RawArgs != "" {
		var args map[string]interface{}
		if json.Unmarshal([]byte(tc.RawArgs), &args) == nil && reflect.DeepEqual(args, tc.Args) {
			return tc.RawArgs
		}
	}
	b, _ := json.Marshal(tc.Args)
	return string(b)
}

// Thinking control styles (ProviderConfig.Thinking.Style).
const (
	thinkingStyleZAI  = "zai"  // thinking: {type, budget_tokens}
	thinkingStyleOMLX = "omlx" // chat_template_kwargs.enable_thinking, thinking_budget
)

// thinkingStyle picks how thinking is switched when the config does not say:
// a server on this machine, the local network or a tailnet takes oMLX's form
// (vLLM and llama.cpp read the same switch); anything else z.ai's.
func thinkingStyle(configured, baseURL string) string {
	if configured != "" {
		return configured
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return thinkingStyleZAI
	}
	host := strings.ToLower(u.Hostname())
	if ip := net.ParseIP(host); ip != nil {
		_, shared, _ := net.ParseCIDR("100.64.0.0/10") // tailnets
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || shared.Contains(ip) {
			return thinkingStyleOMLX
		}
		return thinkingStyleZAI
	}
	if host != "" && !strings.Contains(host, ".") {
		return thinkingStyleOMLX
	}
	for _, suffix := range []string{".local", ".lan", ".internal", ".home.arpa", ".ts.net"} {
		if strings.HasSuffix(host, suffix) {
			return thinkingStyleOMLX
		}
	}
	return thinkingStyleZAI
}

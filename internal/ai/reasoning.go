package ai

import (
	"encoding/json"
	"strings"
)

// Reasoning is a model's thinking, returned by an OpenAI-compatible server
// next to the answer (oMLX, vLLM, z.ai).
//
// It is sent back on the assistant messages of the same turn. The model wrote
// its tool call after thinking; without the thinking the chat template renders
// an empty think block there: the model loses its plan between tool calls, and
// the server's cached copy of its reply no longer matches.
//
// It is not stored: a later turn sends the reply's text only, as before.
type Reasoning struct {
	Text string
	// Field is the message field it arrived in, and goes back in.
	Field string
	// Provider is the configured provider that returned it. No other one is
	// sent it: a strict API rejects fields it does not know.
	Provider string
}

// reasoningFields are the names servers use: "reasoning_content" (oMLX, z.ai,
// DeepSeek, older vLLM) and "reasoning" (newer vLLM, OpenRouter).
var reasoningFields = [...]string{"reasoning_content", "reasoning"}

// reasoningIn returns the thinking text of a message or stream delta and the
// field that held it.
func reasoningIn(m map[string]interface{}) (text, field string) {
	for _, f := range reasoningFields {
		if s, ok := m[f].(string); ok && s != "" {
			return s, f
		}
	}
	return "", ""
}

// newReasoning returns nil for blank text.
func (o *OpenAIProvider) newReasoning(text, field string) *Reasoning {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return &Reasoning{Text: text, Field: field, Provider: o.name}
}

// addReasoning puts msg's thinking on the converted message when this
// provider produced it and sending it back is not switched off.
func (o *OpenAIProvider) addReasoning(converted map[string]interface{}, msg ChatMessage) {
	r := msg.Reasoning
	if r == nil || msg.Role != "assistant" || r.Provider != o.name {
		return
	}
	if o.thinking != nil && o.thinking.SendBack != nil && !*o.thinking.SendBack {
		return
	}
	converted[r.Field] = r.Text
}

// argumentsJSON is the call's arguments as sent back to the server.
func (tc ToolCall) argumentsJSON() string {
	if tc.RawArgs != "" {
		return tc.RawArgs
	}
	if tc.Args == nil {
		return "{}" // not "null": chat templates iterate over the object
	}
	b, _ := json.Marshal(tc.Args)
	return string(b)
}

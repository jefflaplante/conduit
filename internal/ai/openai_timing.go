package ai

import "conduit/internal/activity"

// omlxRequestIDHeader carries oMLX's own id of a request, the one its
// activity feed lists. A streamed reply has it before the prompt is read.
const omlxRequestIDHeader = "X-oMLX-Request-ID"

// CallTiming is what a server said about its own work in the usage block.
type CallTiming struct {
	activity.ServerTiming
	// ReasoningTokens is the part of the output that was thinking.
	ReasoningTokens int
}

// parseUsageTiming reads the timing fields oMLX adds to usage, and the
// reasoning token count OpenAI does. Absent fields stay zero; a negative
// or absurd number is dropped.
func parseUsageTiming(m map[string]interface{}) CallTiming {
	pos := func(key string) float64 {
		if v := getFloat64(m, key); v > 0 && v < 1e7 {
			return v
		}
		return 0
	}
	t := CallTiming{ServerTiming: activity.ServerTiming{
		PromptTokensPerSecond:     pos("prompt_tokens_per_second"),
		GenerationTokensPerSecond: pos("generation_tokens_per_second"),
		GenerationSeconds:         pos("generation_duration"),
		TimeToFirstToken:          pos("time_to_first_token"),
	}}
	if d, ok := m["completion_tokens_details"].(map[string]interface{}); ok {
		t.ReasoningTokens = max(int(getFloat64(d, "reasoning_tokens")), 0)
	}
	return t
}

// responseTiming is parseUsageTiming for a whole non-streamed response.
func responseTiming(resp map[string]interface{}) CallTiming {
	u, _ := resp["usage"].(map[string]interface{})
	return parseUsageTiming(u)
}

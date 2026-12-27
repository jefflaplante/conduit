package prompteval

import (
	"context"
	"fmt"
	"strings"
	"time"

	"conduit/internal/ai"
)

// Speed settings: turns of the replayed conversation, the exchanges it
// already holds before the first, and the size of each. The earlier ones,
// about 20,000 tokens, are what a working session carries; with a short
// history a prefix cache that is lost every turn costs next to nothing and
// the test shows no difference.
const (
	speedTurns      = 6
	speedEarlier    = 20
	speedReplyWords = 700
)

// SpeedSample is one turn of the replayed conversation.
type SpeedSample struct {
	Capture      string  `json:"capture"`
	Turn         int     `json:"turn"` // 1 = cold, no conversation to reuse yet
	PromptTokens int     `json:"prompt_tokens"`
	CachedTokens int     `json:"cached_tokens"`
	FirstText    float64 `json:"first_text_seconds"` // 0 = the model sent no text
	Total        float64 `json:"total_seconds"`
}

// Speed replays one fixed conversation with each capture, a minute passing
// between turns, and records what the provider served from its prefix cache
// and how long the first text took. The replies in the history are fixed, so
// both captures carry the same conversation and only the prompt, the tools
// and where the clock sits differ. Rounds alternate the order of the
// captures. A unique first line keeps a round from reusing another's cache;
// the prompt and the tools may be reused, as they are in production.
func Speed(ctx context.Context, p ai.Provider, model string, captures []*Capture, rounds int, done func(SpeedSample)) ([]SpeedSample, error) {
	reply := strings.TrimSpace(strings.Repeat("The build finished and every check passed. ", speedReplyWords/7))
	var out []SpeedSample
	for round := range rounds {
		for i := range captures {
			capture := captures[(i+round)%len(captures)]
			nonce := fmt.Sprintf("Session %s-%d-%d.", time.Now().UTC().Format("150405.000"), round, i)
			history := make([]ai.ChatMessage, 0, 2*(speedEarlier+speedTurns))
			for n := range speedEarlier {
				history = append(history,
					ai.ChatMessage{Role: "user", Content: fmt.Sprintf("%s Earlier check %d.", nonce, n+1)},
					ai.ChatMessage{Role: "assistant", Content: reply})
			}
			for turn := 1; turn <= speedTurns; turn++ {
				now := caseTime.Add(time.Duration(turn) * time.Minute)
				text := fmt.Sprintf("Status check %d. Reply with the single word OK and call no tool.", turn)
				msgs := []ai.ChatMessage{{Role: "system", Content: capture.SystemAt(model, now)}}
				msgs = append(msgs, history...)
				msgs = append(msgs, ai.ChatMessage{Role: "user", Content: capture.UserAt(text, model, now)})
				start := time.Now()
				resp, first, err := generate(ctx, p, &ai.GenerateRequest{
					Model: model, Messages: msgs, Tools: capture.Tools, MaxTokens: capture.MaxTokens,
				})
				if err != nil {
					return out, fmt.Errorf("%s, turn %d: %w", capture.Label, turn, err)
				}
				s := SpeedSample{
					Capture: capture.Label, Turn: turn,
					PromptTokens: resp.Usage.Context(), CachedTokens: resp.Usage.CacheReadInputTokens,
					FirstText: first.Seconds(), Total: time.Since(start).Seconds(),
				}
				out = append(out, s)
				if done != nil {
					done(s)
				}
				// Stored history is the bare text, as the gateway keeps it.
				history = append(history, ai.ChatMessage{Role: "user", Content: text}, ai.ChatMessage{Role: "assistant", Content: reply})
			}
		}
	}
	return out, nil
}

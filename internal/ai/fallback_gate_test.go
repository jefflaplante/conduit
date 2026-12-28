package ai

import (
	"context"
	"fmt"
	"testing"
)

// A gate that refuses the fallback model leaves the original error; one
// that allows it changes nothing.
func TestFallbackGate(t *testing.T) {
	for _, allow := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("allow=%v stream=%v", allow, stream), func(t *testing.T) {
				router, primary, fallback := newFallbackTestRouter(t)
				primary.SetResponses([]MockResponse{{Error: fmt.Errorf("400 quota exceeded for model claude-haiku-4-5")}})
				fallback.AddResponse("from the fallback", nil)
				var asked []string
				ctx := WithFallbackGate(context.Background(), func(m string) bool { asked = append(asked, m); return allow })
				var err error
				if stream {
					_, err = router.GenerateResponseStreaming(ctx, newFallbackSession(t), "hello", "primary", "claude-haiku-4-5-20251001", func(string, bool) {})
				} else {
					_, err = router.GenerateResponseWithToolsAndProgress(ctx, newFallbackSession(t), "hello", "primary", "claude-haiku-4-5-20251001", nil)
				}
				if (err == nil) != allow || (fallback.GetCallCount() == 1) != allow {
					t.Fatalf("err %v, fallback calls %d", err, fallback.GetCallCount())
				}
				if len(asked) == 0 || asked[0] != "fallbackprov/fb-model-x" {
					t.Fatalf("gate asked about %v", asked)
				}
			})
		}
	}
}

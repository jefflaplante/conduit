package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"conduit/internal/ai"
	"conduit/internal/tools"
)

func withCoalesce(t *testing.T, d time.Duration) {
	t.Helper()
	old := deltaCoalesce
	deltaCoalesce = d
	t.Cleanup(func() { deltaCoalesce = old })
}

func deltaTexts(frames []map[string]interface{}) []string {
	var out []string
	for _, f := range frames {
		if f["type"] == "stream_delta" {
			out = append(out, f["delta"].(string))
		}
	}
	return out
}

// A burst of deltas leaves as the first delta at once and the rest as one
// frame; no text is lost, reordered or sent after the frame that follows.
func TestSinkCoalescesDeltaBurst(t *testing.T) {
	withCoalesce(t, time.Hour) // only an explicit flush sends held text
	gw, store := newTestGatewayWithSessions(t)
	sess, _ := store.GetOrCreateSession("u-a", "tui_a")
	a := liveClient(t, gw, "a", "u-a", "aegis-mac", true)
	a.Watch(sess.Key)
	s := &wsTurnSink{g: gw, client: a, sessionKey: sess.Key, requestID: "r1", userText: "go"}
	ctx := ai.WithCurrentUserMessageID(context.Background(), "m-1")
	cb := s.Begin(ctx)

	cb("one ", false) // first text after a pause: immediate
	if got := deltaTexts(turnFrames(t, a)); len(got) != 1 || got[0] != "one " {
		t.Fatalf("first delta not sent at once: %q", got)
	}
	cb("two ", false)
	cb("three ", false)
	if got := deltaTexts(turnFrames(t, a)); len(got) != 0 {
		t.Fatalf("burst not held: %q", got)
	}

	// A tool event flushes the held text first.
	s.ToolEvent(ctx, tools.ToolEventInfo{ToolName: "WebSearch", EventType: "start"})
	frames := turnFrames(t, a)
	if len(frames) != 2 || frames[0]["type"] != "stream_delta" || frames[0]["delta"] != "two three " || frames[1]["type"] != "tool_event" {
		t.Fatalf("held text did not precede the tool event: %v", frames)
	}

	// The end of the model's message flushes; stream_end follows.
	cb("four ", false)
	cb("five", true)
	s.Finish(ctx, &TurnResult{Content: "one two three four five", Raw: "one two three four five", ReplyMessageID: "m-2"})
	frames = turnFrames(t, a)
	if got := strings.Join(deltaTexts(frames), ""); got != "four five" {
		t.Fatalf("tail = %q", got)
	}
	if last := frames[len(frames)-1]; last["type"] != "stream_end" {
		t.Fatalf("last frame = %v", last["type"])
	}
}

// Held text goes out by itself once the interval has passed.
func TestSinkCoalesceTimerFlushes(t *testing.T) {
	withCoalesce(t, 20*time.Millisecond)
	gw, store := newTestGatewayWithSessions(t)
	sess, _ := store.GetOrCreateSession("u-a", "tui_a")
	a := liveClient(t, gw, "a", "u-a", "aegis-mac", true)
	a.Watch(sess.Key)
	s := &wsTurnSink{g: gw, client: a, sessionKey: sess.Key, requestID: "r1", userText: "go"}
	cb := s.Begin(ai.WithCurrentUserMessageID(context.Background(), "m-1"))
	cb("one ", false)
	cb("two ", false)
	cb("three", false)

	var got []string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && strings.Join(got, "") != "one two three" {
		got = append(got, deltaTexts(turnFrames(t, a))...)
		time.Sleep(5 * time.Millisecond)
	}
	if strings.Join(got, "") != "one two three" || len(got) > 2 {
		t.Fatalf("timer flush: %q", got)
	}
}

// Deltas slower than the interval each go out at once.
func TestSinkCoalesceSlowStreamUnchanged(t *testing.T) {
	withCoalesce(t, 5*time.Millisecond)
	gw, store := newTestGatewayWithSessions(t)
	sess, _ := store.GetOrCreateSession("u-a", "tui_a")
	a := liveClient(t, gw, "a", "u-a", "aegis-mac", true)
	a.Watch(sess.Key)
	s := &wsTurnSink{g: gw, client: a, sessionKey: sess.Key, requestID: "r1", userText: "go"}
	cb := s.Begin(ai.WithCurrentUserMessageID(context.Background(), "m-1"))
	for _, w := range []string{"one ", "two ", "three"} {
		time.Sleep(10 * time.Millisecond)
		cb(w, false)
		if got := deltaTexts(turnFrames(t, a)); len(got) != 1 || got[0] != w {
			t.Fatalf("delta %q not sent at once: %q", w, got)
		}
	}
}

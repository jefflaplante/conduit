package ai

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"conduit/internal/config"
	"conduit/internal/sessions"
)

// twoTurns builds the messages of two consecutive turns of one session whose
// dynamic blocks (clocks) differ, the way the router does.
func twoTurns(t *testing.T) (first, second []ChatMessage) {
	t.Helper()
	r, store, sess := newHistoryRouter(t, config.DefaultHistoryConfig())
	for n := 0; n < 4; n++ {
		addTurn(t, store, sess.Key, n)
	}
	build := func(text, clock string) []ChatMessage {
		row, err := store.AddMessage(sess.Key, "user", text, nil)
		if err != nil {
			t.Fatal(err)
		}
		msgs, err := r.buildChatMessagesWithSystemPrompt(WithCurrentUserMessageID(context.Background(), row.ID), sess, text,
			[]SystemBlock{
				{Type: "text", Text: strings.Repeat("static ", 2000)},
				{Type: "text", Text: "Current time: " + clock, Dynamic: true},
			})
		if err != nil {
			t.Fatal(err)
		}
		return msgs
	}
	first = build("first question", "09:01")
	if _, err := store.AddMessage(sess.Key, "assistant", "first answer", nil); err != nil {
		t.Fatal(err)
	}
	return first, build("second question", "09:02")
}

// Two turns a minute apart must share their bytes from the start of the
// request through the end of the first turn's history: that is what an
// automatic prefix cache (OpenAI-compatible servers) can reuse.
func TestTurnContext_HistoryStaysInSharedPrefixOpenAI(t *testing.T) {
	first, second := twoTurns(t)
	p, err := NewOpenAIProvider(config.ProviderConfig{Name: "p", BaseURL: "http://127.0.0.1:1", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	a, b := p.convertMessagesToOpenAI(first, "m"), p.convertMessagesToOpenAI(second, "m")
	for i := range a[:len(a)-1] {
		x, _ := json.Marshal(a[i])
		y, _ := json.Marshal(b[i])
		if string(x) != string(y) {
			t.Fatalf("message %d differs between turns:\n%.200s\n%.200s", i, x, y)
		}
	}
	if strings.Contains(a[0]["content"].(string), "09:01") {
		t.Error("the clock is in the system message")
	}
	last := b[len(b)-1]["content"].(string)
	if want := "<turn_context>\nCurrent time: 09:02\n</turn_context>\n\nsecond question"; last != want {
		t.Errorf("last message = %q, want %q", last, want)
	}
	if got := b[len(b)-3]["content"]; got != "first question" {
		t.Errorf("history keeps the old turn context: %q", got)
	}
}

// With explicit breakpoints the first request of a turn must mark the end of
// the history: the entry it writes there is the one the next turn reads.
func TestTurnContext_AnthropicMarksEndOfHistory(t *testing.T) {
	first, second := twoTurns(t)
	server, raw := newCachingTestServer(t)
	p, err := NewAnthropicProvider(providerCfgCaching(server.URL, allCaching))
	if err != nil {
		t.Fatal(err)
	}
	p.isOAuth, p.authCfg = false, nil
	send := func(msgs []ChatMessage) ([]string, []interface{}) {
		if _, err := p.GenerateResponse(context.Background(), &GenerateRequest{Model: "claude-sonnet-4-6", MaxTokens: 100, Messages: msgs}); err != nil {
			t.Fatal(err)
		}
		return capturedMessages(t, raw), capturedRequest(t, raw)["messages"].([]interface{})
	}
	a, wire := send(first)
	b, _ := send(second)
	if !isPrefix(a[:len(a)-1], b) {
		t.Fatal("history of the first turn is not a prefix of the second turn's messages")
	}
	if countCacheControl(wire[len(wire)-2]) != 1 {
		t.Errorf("no breakpoint on the last history message: %v", wire[len(wire)-2])
	}
}

func TestTurnContext_KeptApartFromContent(t *testing.T) {
	r := &Router{}
	img := Attachment{Type: "image", MediaType: "image/png", Data: []byte("x")}
	msgs, err := r.buildChatMessagesWithSystemPrompt(WithAttachments(context.Background(), []Attachment{img}), &sessions.Session{Key: "k"}, "look",
		[]SystemBlock{{Type: "text", Text: "static"}, {Type: "text", Text: "now", Dynamic: true}, {Type: "text", Text: "more", Dynamic: true}})
	if err != nil {
		t.Fatal(err)
	}
	if msgs[0].Content != "static" || len(msgs[0].SystemBlocks) != 1 {
		t.Errorf("system message = %+v", msgs[0])
	}
	user := msgs[len(msgs)-1]
	if user.Content != "look" || user.TurnContext != "now\n\nmore" {
		t.Errorf("user message = %+v", user)
	}
	want := "<turn_context>\nnow\n\nmore\n</turn_context>\n\nlook"
	if got := extractLastUserMessage(msgs); got != want {
		t.Errorf("claude-code text = %q", got)
	}
	// The attachment paths of both wire formats carry it too.
	enc := base64.StdEncoding.EncodeToString(img.Data)
	o, _ := json.Marshal((&OpenAIProvider{}).convertMessagesToOpenAI(msgs, "m"))
	a, _ := json.Marshal((&AnthropicProvider{}).convertMessagesToAnthropic(msgs[1:]))
	for name, wire := range map[string]string{"openai": string(o), "anthropic": string(a)} {
		if !strings.Contains(wire, enc) || !strings.Contains(wire, "turn_context") || !strings.Contains(wire, "look") {
			t.Errorf("%s request lost the image, the context or the text: %s", name, wire)
		}
	}
	if estimateChatMessageChars(user) < len(want) {
		t.Error("context guard does not count the turn context")
	}
}

func TestPromptText_NoContextIsContent(t *testing.T) {
	if got := (ChatMessage{Role: "user", Content: "hi"}).PromptText(); got != "hi" {
		t.Errorf("PromptText = %q", got)
	}
}

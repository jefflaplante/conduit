package trainer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"conduit/internal/ai"
)

// Every client and figure here is invented.

const (
	robin = "client-robin"
	sam   = "client-sam"
)

type repsCall struct {
	tool string
	args map[string]any
}

// fakeReps answers for two clients and writes down what it was asked.
type fakeReps struct {
	mu    sync.Mutex
	calls []repsCall
}

func (f *fakeReps) Call(_ context.Context, tool string, args map[string]any) (*Answer, error) {
	f.mu.Lock()
	f.calls = append(f.calls, repsCall{tool, args})
	f.mu.Unlock()
	names := map[string]string{robin: "Robin Example", sam: "Sam Sample"}
	name, ok := names[args["client"].(string)]
	if !ok {
		return nil, &Refusal{Reason: "no such client"}
	}
	answer := func(content string, data any) (*Answer, error) {
		raw, err := json.Marshal(data)
		return &Answer{Content: content, Data: raw}, err
	}
	routine := map[string]any{"id": "r1", "name": "Robin day A", "note": "", "rev": 3,
		"items": []any{map[string]any{"exercise_id": "squat", "rest_s": 120, "note": "robin: slow down"}}}
	switch tool {
	case "trainer_brief":
		return answer("", map[string]any{"name": name, "item_schema": map[string]any{"type": "object"}, "tools": []any{
			map[string]any{"name": "history", "description": "Sessions.", "input_schema": map[string]any{"type": "object"}},
			map[string]any{"name": "programme_get", "description": "The program.", "input_schema": map[string]any{"type": "object"}}}})
	case "trainer_read":
		if args["tool"] == "programme_get" {
			return answer("Robin day A", map[string]any{"programme": map[string]any{"routines": []any{routine}}})
		}
		return answer("Squat 3 x 5 at 100 kg. Note: ROBIN felt good", nil)
	case "trainer_propose":
		routine["rev"], routine["name"], routine["items"] = 4, args["name"], args["items"]
		return answer("", map[string]any{"routine": routine, "exercises": []any{map[string]any{"id": "squat", "name": "Squat"}}})
	}
	return nil, &Refusal{Reason: "no such tool"}
}

// model answers from a script and keeps what it was sent.
type model struct {
	mu   sync.Mutex
	says []any // *ai.GenerateResponse, error, or func(ctx)
	sent [][]ai.ChatMessage
	with [][]ai.Tool
}

func (m *model) generate(ctx context.Context, messages []ai.ChatMessage, tools []ai.Tool) (*ai.GenerateResponse, error) {
	m.mu.Lock()
	m.sent, m.with = append(m.sent, messages), append(m.with, tools)
	if len(m.says) == 0 {
		m.mu.Unlock()
		return &ai.GenerateResponse{Content: "Done."}, nil
	}
	next := m.says[0]
	m.says = m.says[1:]
	m.mu.Unlock()
	switch n := next.(type) {
	case error:
		return nil, n
	case func(context.Context):
		n(ctx)
		return nil, ctx.Err()
	}
	return next.(*ai.GenerateResponse), nil
}

func (m *model) all(t *testing.T) string {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	raw, err := json.Marshal([]any{m.sent, m.with})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func asks(name string, args map[string]any) *ai.GenerateResponse {
	return &ai.GenerateResponse{ToolCalls: []ai.ToolCall{{ID: "c1", Name: name, Args: args}}}
}

func service(t *testing.T, says ...any) (*Service, *model, *fakeReps, string) {
	t.Helper()
	dir, m, r := t.TempDir(), &model{says: says}, &fakeReps{}
	s := New(dir, r, m.generate, context.Background, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return s, m, r, dir
}

func settled(t *testing.T, s *Service, client, id string) *View {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for since := int64(0); ; {
		v, err := s.Get(ctx, client, id, since)
		if err != nil {
			t.Fatal(err)
		}
		if v.State != StateThinking {
			all, _ := s.Get(ctx, client, id, 0)
			return all
		}
		if ctx.Err() != nil {
			t.Fatal("no answer")
		}
		since = v.Rev
	}
}

func ask(t *testing.T, s *Service, client, id, text string) *View {
	t.Helper()
	v, err := s.Send(context.Background(), client, id, Message{Text: text, About: "Their program is Robin's block, week 2", Now: "Friday 1 January 2027, 10:00"})
	if err != nil {
		t.Fatal(err)
	}
	return settled(t, s, client, v.ID)
}

// The name is in the client's record, the message, the line about the
// program, the log and the program; none of it reaches the model.
func TestTheNameStaysHere(t *testing.T) {
	s, m, _, dir := service(t, asks("reps_history", nil), asks("reps_programme_get", nil), &ai.GenerateResponse{Content: "The client is fine."})
	v := ask(t, s, robin, "", "How is Robin doing? And Example's squat?")
	if sent := strings.ToLower(m.all(t)); strings.Contains(sent, "robin") || strings.Contains(sent, "example") {
		t.Errorf("the name was sent: %s", sent)
	}
	if v.Items[0].Text != "How is Robin doing? And Example's squat?" || v.Items[len(v.Items)-1].Text != "The client is fine." {
		t.Errorf("what the trainer sees: %+v", v.Items)
	}
	info, err := os.Stat(filepath.Join(Dir(dir), robin, v.ID+".json"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the file: %v %v", info, err)
	}
}

// Whatever the model asks for, reps is only ever asked about this client,
// and only what is on the list.
func TestOnlyThisClient(t *testing.T) {
	tries := []any{
		asks("reps_history", map[string]any{"client": sam}),
		asks("trainer_read", map[string]any{"client": sam, "tool": "history"}),
		asks("reps_trainer_read", map[string]any{"client": sam}),
		asks("reps_sync", nil), asks("history", nil), asks("Brain", nil), asks("Bash", map[string]any{"command": "ls"}), asks("Read", nil),
		asks("reps_routine_put", map[string]any{"client": sam, "name": "x", "items": []any{}, "base_rev": 0.0}),
	}
	s, m, r, _ := service(t, tries...)
	ask(t, s, robin, "", "Go on")
	for _, c := range r.calls {
		if c.args["client"] != robin {
			t.Errorf("reps was asked about %v: %+v", c.args["client"], c)
		}
		if c.tool == "trainer_read" && c.args["tool"] != "history" && c.args["tool"] != "programme_get" {
			t.Errorf("read %v", c.args["tool"])
		}
	}
	var names []string
	for _, tool := range m.with[0] {
		names = append(names, tool.Name)
	}
	if got := strings.Join(names, " "); got != "reps_history reps_programme_get reps_routine_put" {
		t.Errorf("tools: %s", got)
	}
	if m.sent[0][0].Content != rules || len(m.sent[0]) != 2 {
		t.Errorf("more than the rules and the message was sent: %+v", m.sent[0])
	}
	refused := 0
	for _, msg := range m.sent[len(m.sent)-1] {
		if msg.IsError && strings.Contains(msg.Content, "There is no tool") {
			refused++
		}
	}
	if refused != 7 {
		t.Errorf("%d of 7 unknown tools were refused", refused)
	}
}

func TestACardIsTheTrainersToDecide(t *testing.T) {
	s, m, r, _ := service(t, asks("reps_routine_put", map[string]any{"id": "r1", "name": "the client day A", "base_rev": 3.0,
		"items": []any{map[string]any{"exercise_id": "squat", "rest_s": 180.0, "note": "the client: slow down"}}}), &ai.GenerateResponse{Content: "More rest."})
	v := ask(t, s, robin, "", "More rest?")
	var card Item
	for _, i := range v.Items {
		if i.Kind == "card" {
			card = i
		}
	}
	// The name is back where the model never saw it.
	if card.State != "waiting" || card.Text != "Robin day A" || !strings.Contains(string(card.Program), "robin: slow down") || !strings.Contains(string(card.Program), `"name":"Robin day A"`) {
		t.Fatalf("the card: %+v %s", card, card.Program)
	}
	for _, c := range r.calls {
		if c.tool != "trainer_brief" && c.tool != "trainer_read" && c.tool != "trainer_propose" {
			t.Errorf("something was written: %s", c.tool)
		}
	}
	d := Decision{State: "accepted", Lines: []string{"Squat: rest 180 s, was 120 s"}}
	if _, err := s.Decide(robin, v.ID, card.ID, d); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(robin, v.ID, card.ID, d); err != nil {
		t.Errorf("the same again: %v", err)
	}
	if _, err := s.Decide(robin, v.ID, card.ID, Decision{State: "declined"}); err == nil {
		t.Error("decided twice")
	}
	ask(t, s, robin, v.ID, "And now?")
	last := m.sent[len(m.sent)-1]
	if got := last[len(last)-1].Content; !strings.Contains(got, "accepted the suggested change to the client day A") {
		t.Errorf("the model is not told: %s", got)
	}
	ask(t, s, robin, v.ID, "And then?")
	last = m.sent[len(m.sent)-1]
	if got := last[len(last)-1].Content; strings.Contains(got, "accepted") {
		t.Errorf("told twice: %s", got)
	}
}

func TestABrokenAnswerGoesOn(t *testing.T) {
	s, m, _, dir := service(t, errors.New("down: How is Robin"), &ai.GenerateResponse{Content: "Here."})
	v := ask(t, s, robin, "", "Hello")
	if v.State != StateStuck || strings.Contains(v.Items[1].Text, "Robin") {
		t.Fatalf("after a failure: %+v", v)
	}
	if v = ask(t, s, robin, v.ID, ""); v.State != StateIdle || v.Items[len(v.Items)-1].Text != "Here." {
		t.Fatalf("going on: %+v", v)
	}
	if n := len(m.sent[1]); n != 2 {
		t.Errorf("%d messages, want the rules and one", n)
	}
	// Another gateway finds it as it was.
	again := New(dir, &fakeReps{}, m.generate, context.Background, slog.Default())
	if got, err := again.Get(context.Background(), robin, v.ID, 0); err != nil || len(got.Items) != len(v.Items) {
		t.Errorf("read again: %+v %v", got, err)
	}
	if list, err := again.List(robin); err != nil || len(list) != 1 || list[0].Title != "Hello" {
		t.Errorf("the list: %+v %v", list, err)
	}
	if list, err := again.List(sam); err != nil || len(list) != 0 {
		t.Errorf("the other client's list: %+v %v", list, err)
	}
	if _, err := again.Get(context.Background(), sam, v.ID, 0); !errors.Is(err, ErrNotFound) {
		t.Errorf("read as the other client's: %v", err)
	}
}

func TestStopAndForget(t *testing.T) {
	hang := func(ctx context.Context) { <-ctx.Done() }
	s, _, _, dir := service(t, hang, hang)
	v, err := s.Send(context.Background(), robin, "", Message{Text: "Hello"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Send(context.Background(), robin, v.ID, Message{Text: "More"}); !errors.Is(err, ErrBusy) {
		t.Errorf("a message in the middle: %v", err)
	}
	if err := s.Stop(robin, v.ID); err != nil {
		t.Fatal(err)
	}
	if got := settled(t, s, robin, v.ID); got.State != StateIdle {
		t.Errorf("stopped: %+v", got)
	}
	// Forgotten in the middle of an answer: nothing comes back.
	if _, err := s.Send(context.Background(), robin, v.ID, Message{Text: "More"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Forget(robin); err != nil {
		t.Fatal(err)
	}
	for range 50 {
		s.mu.Lock()
		n := s.running
		s.mu.Unlock()
		if n == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(Dir(dir), robin)); !os.IsNotExist(err) {
		t.Errorf("the folder is still there: %v", err)
	}
	if _, err := s.Get(context.Background(), robin, v.ID, 0); !errors.Is(err, ErrNotFound) {
		t.Errorf("a forgotten conversation: %v", err)
	}
	if _, err := s.Send(context.Background(), "nobody", "", Message{Text: "Hi"}); err == nil {
		t.Error("a conversation about nobody")
	}
	for _, id := range []string{"..", "../x", "", "a/b"} {
		if _, err := s.List(id); err == nil {
			t.Errorf("listed %q", id)
		}
	}
}

func TestALongConversationIsCutAtATurn(t *testing.T) {
	big := strings.Repeat("x", 150_000)
	all := []ai.ChatMessage{{Role: "user", Content: big}, {Role: "assistant", Content: big}, {Role: "user", Content: "b"},
		{Role: "assistant", ToolCalls: []ai.ToolCall{{ID: "1"}}}, {Role: "tool", Content: big}, {Role: "assistant", Content: big}, {Role: "user", Content: "c"}}
	got := recent(all)
	if len(got) != 5 || got[0].Content != "b" {
		t.Errorf("%d messages from %q", len(got), got[0].Content[:1])
	}
	if got := recent(all[:1]); len(got) != 1 {
		t.Error("one message is always sent")
	}
}

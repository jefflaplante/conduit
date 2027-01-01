package trainer

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"conduit/internal/ai"
)

// States of a conversation. Stuck is an answer that broke off and can be
// gone on with.
const (
	StateIdle     = "idle"
	StateThinking = "thinking"
	StateStuck    = "stuck"
)

// Item is one thing in a conversation as the trainer sees it.
type Item struct {
	ID string `json:"id"`
	// Kind is you, coach, tool, card or note.
	Kind   string `json:"kind"`
	Text   string `json:"text"`
	Failed bool   `json:"failed,omitempty"`
	// A card: waiting, accepted, declined or failed, what it said once it
	// was decided, and until then the day it proposes, in the shape of the
	// programme in an answer to a sync.
	State   string          `json:"state,omitempty"`
	Lines   []string        `json:"lines,omitempty"`
	Program json.RawMessage `json:"program,omitempty"`
	// Told: the model knows what was decided.
	Told bool `json:"told,omitempty"`
	// Rev is the conversation's when the item last changed.
	Rev int64 `json:"rev"`
}

// talkData is a conversation's file. Messages are as the model has them,
// without the client's name; Items are as the trainer wrote and read them.
type talkData struct {
	ID       string           `json:"id"`
	Client   string           `json:"client"`
	Title    string           `json:"title"`
	Made     time.Time        `json:"made"`
	Updated  time.Time        `json:"updated"`
	State    string           `json:"state"`
	Rev      int64            `json:"rev"`
	Next     int              `json:"next"`
	CostUSD  float64          `json:"cost_usd"`
	Items    []Item           `json:"items"`
	Messages []ai.ChatMessage `json:"messages"`
}

// Summary is a conversation in the list.
type Summary struct {
	ID      string    `json:"id"`
	Title   string    `json:"title"`
	Updated time.Time `json:"updated"`
	CostUSD float64   `json:"cost_usd,omitempty"`
}

func sortLatest(s []Summary) {
	slices.SortFunc(s, func(a, b Summary) int {
		return cmp.Or(b.Updated.Compare(a.Updated), strings.Compare(a.ID, b.ID))
	})
}

// View is a conversation, or what changed in it after a rev.
type View struct {
	ID      string  `json:"id"`
	Rev     int64   `json:"rev"`
	State   string  `json:"state"`
	CostUSD float64 `json:"cost_usd,omitempty"`
	Items   []Item  `json:"items"`
}

type talk struct {
	s       *Service
	client  string
	mu      sync.Mutex
	d       talkData
	changed chan struct{} // closed at the next change
	cancel  context.CancelFunc
	stopped bool // the trainer stopped this answer
	gone    bool // deleted: nothing is written any more
}

func newTalk(s *Service, client string) *talk {
	return &talk{s: s, client: client, changed: make(chan struct{})}
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (t *talk) view(since int64) *View {
	t.mu.Lock()
	defer t.mu.Unlock()
	v := &View{ID: t.d.ID, Rev: t.d.Rev, State: t.d.State, CostUSD: t.d.CostUSD, Items: []Item{}}
	for _, i := range t.d.Items {
		if i.Rev > since {
			v.Items = append(v.Items, i)
		}
	}
	return v
}

// save counts a change, keeps it and wakes who waits for it. Under t.mu.
func (t *talk) save() {
	close(t.changed)
	t.changed = make(chan struct{})
	if t.gone {
		return
	}
	t.d.Updated = t.s.now()
	if err := t.write(); err != nil {
		t.s.log.Warn("trainer: a conversation was not kept", "component", "trainer", "error_type", fmt.Sprintf("%T", err))
	}
}

func (t *talk) write() error {
	raw, err := json.Marshal(&t.d)
	if err != nil {
		return err
	}
	dir := t.s.folder(t.client)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".new-*") // 0600
	if err != nil {
		return err
	}
	_, err = tmp.Write(raw)
	if err = errors.Join(err, tmp.Close()); err == nil {
		err = os.Rename(tmp.Name(), filepath.Join(dir, t.d.ID+".json"))
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// add puts an item at the end. Under t.mu.
func (t *talk) add(i Item) {
	t.d.Rev++
	t.d.Next++
	i.ID, i.Rev = fmt.Sprintf("i%d", t.d.Next), t.d.Rev
	t.d.Items = append(t.d.Items, i)
}

func (t *talk) state(s string) {
	t.d.Rev++
	t.d.State = s
}

// begin takes the trainer's message and says that it is being answered.
func (t *talk) begin(m Message, who *brief, cancel context.CancelFunc) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case t.gone:
		return ErrNotFound
	case t.d.State == StateThinking:
		return ErrBusy
	case m.Text == "" && t.d.State != StateStuck:
		return &Refusal{Reason: "there is no answer to go on with"}
	}
	if m.Text != "" {
		head := strings.TrimSpace(m.Now + ". " + m.About)
		for i := range t.d.Items {
			c := &t.d.Items[i]
			if c.Kind != "card" || c.Told {
				continue
			}
			switch c.State {
			case "waiting":
				head += " The trainer has not decided on the suggested change to " + c.Text + " yet."
				continue
			case "accepted":
				head += " The trainer accepted the suggested change to " + c.Text + "; it is in the program now."
			case "declined":
				head += " The trainer did not accept the suggested change to " + c.Text + "; nothing was changed."
			default:
				head += " The suggested change to " + c.Text + " could not be made; nothing was changed."
			}
			c.Told = true
		}
		text := withoutName("["+head+"]\n\n"+m.Text, who.name)
		// An answer that was stopped left the last message without one.
		if n := len(t.d.Messages); n > 0 && t.d.Messages[n-1].Role == "user" {
			t.d.Messages[n-1].Content += "\n\n" + text
		} else {
			t.d.Messages = append(t.d.Messages, ai.ChatMessage{Role: "user", Content: text})
		}
		if t.d.Title == "" {
			t.d.Title = firstWords(m.Text, 80)
		}
		t.add(Item{Kind: "you", Text: m.Text})
	}
	t.state(StateThinking)
	t.cancel, t.stopped = cancel, false
	t.save()
	return nil
}

func firstWords(s string, n int) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n-1]) + "…"
}

func (t *talk) stop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.d.State == StateThinking && t.cancel != nil {
		t.stopped = true
		t.cancel()
	}
}

// end is the last of a conversation that is being deleted.
func (t *talk) end() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.gone = true
	if t.cancel != nil {
		t.cancel()
	}
	close(t.changed)
	t.changed = make(chan struct{})
}

func (t *talk) decide(card string, d Decision) error {
	if !slices.Contains([]string{"accepted", "declined", "failed"}, d.State) || len(d.Lines) > 200 {
		return &Refusal{Reason: "a suggested change is accepted, declined or failed"}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.d.Items {
		c := &t.d.Items[i]
		if c.ID != card || c.Kind != "card" {
			continue
		}
		if c.State == d.State {
			return nil
		}
		if c.State != "waiting" {
			return &Refusal{Reason: "this was decided already"}
		}
		t.d.Rev++
		c.State, c.Lines, c.Program, c.Rev = d.State, d.Lines, nil, t.d.Rev
		t.save()
		return nil
	}
	return ErrNotFound
}

const (
	maxRounds = 24
	// maxHistory is how much of a conversation the model is sent, in
	// bytes. Older turns are left out whole.
	maxHistory = 400_000
	maxResult  = 60_000
)

// answer has the model answer, with the tools it asks for, until it is
// done. It is the only loop there is: none of the owner's turn is in it.
func (t *talk) answer(ctx context.Context, who *brief) {
	finish := func(state, note string) {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.stopped {
			state, note = StateIdle, "Stopped."
		}
		if note != "" {
			t.add(Item{Kind: "note", Text: note})
		}
		t.state(state)
		t.cancel = nil
		t.save()
	}
	system := ai.ChatMessage{Role: "system", Content: rules, SystemBlocks: []ai.SystemBlock{{Type: "text", Text: rules}}}
	for range maxRounds {
		t.mu.Lock()
		messages := append([]ai.ChatMessage{system}, recent(t.d.Messages)...)
		t.mu.Unlock()
		resp, err := t.s.generate(ctx, messages, who.tools)
		if err != nil || resp == nil {
			// The reason may quote what was sent, so only its kind is kept.
			t.s.log.Warn("trainer: no answer from the model", "component", "trainer", "error_type", fmt.Sprintf("%T", err))
			finish(StateStuck, "The assistant did not answer.")
			return
		}
		cut := resp.Partial || resp.FinishReason == "length"
		if cut && len(resp.ToolCalls) > 0 {
			finish(StateStuck, "The answer broke off.")
			return
		}
		t.mu.Lock()
		t.d.CostUSD += resp.Usage.CostUSD
		if text := strings.TrimSpace(resp.Content); text != "" {
			t.add(Item{Kind: "coach", Text: text})
			t.save()
		}
		t.mu.Unlock()
		said := ai.ChatMessage{Role: "assistant", Content: resp.Content, ToolCalls: resp.ToolCalls, Reasoning: resp.Reasoning}
		if len(resp.ToolCalls) == 0 {
			if strings.TrimSpace(resp.Content) == "" {
				finish(StateStuck, "The assistant gave no answer.")
				return
			}
			t.mu.Lock()
			t.d.Messages = append(t.d.Messages, said)
			t.mu.Unlock()
			if cut {
				finish(StateIdle, "The answer was cut off at its longest length.")
				return
			}
			finish(StateIdle, "")
			return
		}
		// What was asked for and what came of it are kept together: a
		// conversation never has the one without the other.
		turn := []ai.ChatMessage{said}
		for _, call := range resp.ToolCalls {
			text, failed := t.tool(ctx, who, call)
			if ctx.Err() != nil {
				finish(StateStuck, "The answer took too long.")
				return
			}
			if len(text) > maxResult {
				text = strings.ToValidUTF8(text[:maxResult], "") + "\n[The rest was left out. Ask for less.]"
			}
			turn = append(turn, ai.ChatMessage{Role: "tool", ToolCallID: call.ID, Content: withoutName(text, who.name), IsError: failed})
		}
		t.mu.Lock()
		t.d.Messages = append(t.d.Messages, turn...)
		t.save()
		t.mu.Unlock()
	}
	finish(StateStuck, "The assistant read more and more without an answer.")
}

// recent is the end of a conversation that fits, from a message of the
// trainer's on.
func recent(all []ai.ChatMessage) []ai.ChatMessage {
	size, from := 0, len(all)
	for i := len(all) - 1; i >= 0; i-- {
		size += len(all[i].Content)
		for _, c := range all[i].ToolCalls {
			size += len(c.RawArgs) + 200
		}
		if size > maxHistory && from < len(all) {
			break
		}
		if all[i].Role == "user" {
			from = i
		}
	}
	if from == len(all) {
		from = 0
	}
	return slices.Clone(all[from:])
}

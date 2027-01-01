// Package trainer holds the conversations a personal trainer has about one
// client of theirs.
//
// They are apart from everything else the gateway keeps. A conversation is
// not a session: it is in files of its own, one folder per client, so the
// session search, the Brain, reflection, the nightly consolidation and the
// compaction into shared memory, which all work from sessions, never meet
// it. It has its own short instructions and not the owner's prompt, and a
// closed list of tools, each of them a call of the reps plugin that names
// this one client. There is no tool here that takes a client as an
// argument, or that reaches the owner's training, another client's, a file
// or the network.
//
// The client's name stays here: it is taken out of all that goes to the
// model (names.go).
package trainer

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"conduit/internal/ai"
)

// DirName is the folder under the gateway's data directory.
const DirName = "trainer"

// Dir is the folder of the conversations.
func Dir(dataDir string) string { return filepath.Join(dataDir, DirName) }

// Reps is the plugin that keeps the clients, as far as a conversation uses
// it. An answer that says no is a *Refusal.
type Reps interface {
	Call(ctx context.Context, tool string, args map[string]any) (*Answer, error)
}

// Answer is what reps said.
type Answer struct {
	Content string
	Data    json.RawMessage
}

// Refusal is a no with its reason, in words for the trainer or the model.
type Refusal struct{ Reason string }

func (r *Refusal) Error() string { return r.Reason }

// Generate makes one model call: these messages, these tools, nothing else.
type Generate func(ctx context.Context, messages []ai.ChatMessage, tools []ai.Tool) (*ai.GenerateResponse, error)

// Errors of the service.
var (
	ErrNotFound = errors.New("there is no such conversation")
	ErrBusy     = errors.New("the assistant is still answering")
	ErrFull     = errors.New("too many conversations are being answered; try again in a moment")
	ErrTooLong  = errors.New("the message is too long")
)

const (
	maxRunning = 4
	maxText    = 20_000
	turnTime   = 15 * time.Minute
)

// A client's id and a conversation's name a folder and a file.
var (
	clientShape = regexp.MustCompile(`^[0-9A-Za-z-]{1,64}$`)
	talkShape   = regexp.MustCompile(`^[0-9a-f]{16}$`)
)

// Service holds the conversations of every client, each apart.
type Service struct {
	dir      string
	reps     Reps
	generate Generate
	base     func() context.Context
	log      *slog.Logger
	now      func() time.Time

	mu      sync.Mutex
	open    map[string]*talk // by client/id
	running int
}

// New keeps the conversations under dataDir. Nothing is made there until
// the first one. base is the context answers run in: they outlive the
// request that asked.
func New(dataDir string, reps Reps, generate Generate, base func() context.Context, log *slog.Logger) *Service {
	return &Service{dir: Dir(dataDir), reps: reps, generate: generate, base: base, log: log,
		now: time.Now, open: map[string]*talk{}}
}

func (s *Service) folder(client string) string { return filepath.Join(s.dir, client) }

// List is the conversations about a client, the latest first.
func (s *Service) List(client string) ([]Summary, error) {
	out := []Summary{}
	if !clientShape.MatchString(client) {
		return nil, ErrNotFound
	}
	entries, err := os.ReadDir(s.folder(client))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		t, err := s.find(client, id)
		if err != nil {
			continue
		}
		t.mu.Lock()
		out = append(out, Summary{ID: t.d.ID, Title: t.d.Title, Updated: t.d.Updated, CostUSD: t.d.CostUSD})
		t.mu.Unlock()
	}
	sortLatest(out)
	return out, nil
}

// find is the open conversation, read from its file the first time.
func (s *Service) find(client, id string) (*talk, error) {
	if !clientShape.MatchString(client) || !talkShape.MatchString(id) {
		return nil, ErrNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := client + "/" + id
	if t := s.open[key]; t != nil {
		return t, nil
	}
	raw, err := os.ReadFile(filepath.Join(s.folder(client), id+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	t := newTalk(s, client)
	if err := json.Unmarshal(raw, &t.d); err != nil || t.d.ID != id || t.d.Client != client {
		return nil, ErrNotFound
	}
	if t.d.State == StateThinking {
		// The gateway stopped in the middle of it.
		t.d.State = StateStuck
	}
	s.open[key] = t
	return t, nil
}

// Message is what the trainer sends. About is where the client's program
// stands and Now the date and time where they are, both from the app.
type Message struct {
	Text  string `json:"text"`
	About string `json:"about"`
	Now   string `json:"now"`
}

// Send puts a message in a conversation, a new one when id is "", and has
// it answered. An empty text goes on with an answer that broke off.
func (s *Service) Send(ctx context.Context, client, id string, m Message) (*View, error) {
	m.Text = strings.TrimSpace(m.Text)
	switch {
	case !clientShape.MatchString(client) || id == "" && m.Text == "":
		return nil, ErrNotFound
	case len(m.Text) > maxText || len(m.About) > maxText || len(m.Now) > 200:
		return nil, ErrTooLong
	}
	who, err := s.brief(ctx, client)
	if err != nil {
		return nil, err
	}
	var t *talk
	if id == "" {
		t = newTalk(s, client)
		t.d = talkData{ID: newID(), Client: client, State: StateIdle, Made: s.now()}
	} else if t, err = s.find(client, id); err != nil {
		return nil, err
	}

	s.mu.Lock()
	if s.running >= maxRunning {
		s.mu.Unlock()
		return nil, ErrFull
	}
	if id == "" {
		s.open[client+"/"+t.d.ID] = t
	}
	s.running++
	s.mu.Unlock()
	done := func() {
		s.mu.Lock()
		s.running--
		s.mu.Unlock()
	}
	run, cancel := context.WithTimeout(s.base(), turnTime)
	if err := t.begin(m, who, cancel); err != nil {
		cancel()
		done()
		return nil, err
	}
	go func() {
		defer done()
		defer cancel()
		t.answer(run, who)
	}()
	return t.view(0), nil
}

// Get is a conversation as it is, or the change after since once there is
// one or ctx ends.
func (s *Service) Get(ctx context.Context, client, id string, since int64) (*View, error) {
	t, err := s.find(client, id)
	if err != nil {
		return nil, err
	}
	for {
		t.mu.Lock()
		rev, changed, gone := t.d.Rev, t.changed, t.gone
		t.mu.Unlock()
		if gone {
			return nil, ErrNotFound
		}
		if rev > since {
			return t.view(since), nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return t.view(since), nil
		}
	}
}

// Stop ends the answer that is being written.
func (s *Service) Stop(client, id string) error {
	t, err := s.find(client, id)
	if err != nil {
		return err
	}
	t.stop()
	return nil
}

// Decision is what the trainer did with a suggested change. The app makes
// the change, in the client's program on the device, and says here what
// came of it: accepted, declined or failed. Lines are what the card said.
type Decision struct {
	State string   `json:"state"`
	Lines []string `json:"lines"`
}

// Decide keeps what the trainer did with a card.
func (s *Service) Decide(client, id, card string, d Decision) (*View, error) {
	t, err := s.find(client, id)
	if err != nil {
		return nil, err
	}
	if err := t.decide(card, d); err != nil {
		return nil, err
	}
	return t.view(0), nil
}

// Delete removes one conversation.
func (s *Service) Delete(client, id string) error {
	t, err := s.find(client, id)
	if err != nil {
		return err
	}
	t.end()
	s.mu.Lock()
	delete(s.open, client+"/"+id)
	s.mu.Unlock()
	return os.Remove(filepath.Join(s.folder(client), id+".json"))
}

// Forget removes every conversation about a client.
func (s *Service) Forget(client string) error {
	if !clientShape.MatchString(client) {
		return nil
	}
	s.close(client + "/")
	return os.RemoveAll(s.folder(client))
}

// ForgetAll removes every conversation there is.
func (s *Service) ForgetAll() error {
	s.close("")
	return os.RemoveAll(s.dir)
}

// close ends the open conversations whose key begins with prefix. None of
// them writes to its file after this.
func (s *Service) close(prefix string) {
	s.mu.Lock()
	var gone []*talk
	for key, t := range s.open {
		if strings.HasPrefix(key, prefix) {
			gone = append(gone, t)
			delete(s.open, key)
		}
	}
	s.mu.Unlock()
	for _, t := range gone {
		t.end()
	}
}

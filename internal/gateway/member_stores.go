package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/jefflaplante/vecgo/embedder"

	"conduit/internal/brain"
	"conduit/internal/config"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/sessions"
	"conduit/internal/tools/types"
)

// Member stores (multi-user design 5.2, phase 2). Each household member
// with memory on (members.Limits.Memory) has their own files under
// <data_dir>/members/<id>/: notes/, profile.md and brain.db (their own
// database, same brain.New and migrations as the owner's, recency weight
// included). This file opens and closes members' Brains; member_brain.go
// and member_memory.go bind them, the notes and the member's session
// search to one principal.
//
// Every access checks the registry first, so a member disabled, removed or
// with memory turned off loses their memory at the next call. Writes take
// a per-member lock and check the registry again under it immediately
// before touching a file, so a write racing `member remove --purge` never
// recreates the directory of a removed (tombstoned) member, and parallel
// writes cannot pass a cap between check and write.
//
// Brains are opened lazily under a per-member lock (never the stores'
// global lock), at most maxOpenMemberBrains stay open when idle (least
// recently used closed first), a refused member's Brain is closed as soon
// as no call holds it, and a member re-enabled while an old call still
// holds the Brain waits for it rather than opening a second Brain on the
// same file. Close waits (bounded) for calls in flight. Working memory and
// the scratchpad live in memory, as the owner's do: they survive an idle
// eviction (memberState.kept) and are dropped by a restart, a disable or
// memory off. A gateway
// whose registry lists no member never opens, creates or reads anything
// here (NULL-1).

// memberBrainFile is a member's Brain database inside the member directory.
const memberBrainFile = "brain.db"

// maxOpenMemberBrains bounds the idle member Brains kept open.
const maxOpenMemberBrains = 8

// Bounds on a member's in-memory Brain tiers (never persisted).
const (
	memberMaxWorking = 200
	memberMaxScratch = 50
)

// closeWait bounds how long Close waits for calls in flight.
const closeWait = 10 * time.Second

// Member store refusals. Their text is shown to the model.
var (
	errMemoryOff      = errors.New("memory (Brain) is not enabled on this gateway")
	errMemoryDisabled = errors.New("memory is turned off for this account")
	errStoresClosed   = errors.New("member memory is shutting down")
	errMemoryFailed   = errors.New("this account's memory could not be read or written right now")
)

// memberState is one member's open Brain and locks.
type memberState struct {
	openMu sync.Mutex // guards b, refs, last, doomed; held while opening
	cond   *sync.Cond // on openMu: broadcast when refs drain
	b      *brain.Brain
	refs   int
	last   time.Time
	doomed bool // close when the last call releases it
	// kept is the working memory and scratchpad of a Brain closed only
	// because it was idle, for the next open.
	kept *brain.Volatile

	writeMu sync.Mutex // serializes check-then-write of notes and Brain
}

type memberStores struct {
	reg      *members.Store
	sessions *sessions.Store
	audit    func(members.Event)
	logger   *slog.Logger
	// brainCfg is the gateway's brain config; nil = Brain off for members.
	brainCfg *config.BrainConfig
	maxOpen  int
	// embed makes the embeddings of members' search by meaning; nil = the
	// word search alone (member_index.go).
	embed                     embedder.Embedder
	wordWeight, meaningWeight float64

	// reminders gives a member's reminders (member_reminders.go).
	reminders func(principal.Principal) types.ReminderService
	// photos gives the pictures a member sent (member_photos.go).
	photos func(principal.Principal) types.PhotoService
	// skills gives the skills shared with a member (member_skills.go).
	skills func(principal.Principal) types.SkillService

	mu     sync.Mutex // guards states and closed; never held while opening
	states map[string]*memberState
	closed bool
}

// newMemberStores returns the member stores of the gateway. reg may be nil
// (no members support): every member is then refused.
func newMemberStores(cfg *config.Config, reg *members.Store, store *sessions.Store, audit func(members.Event), logger *slog.Logger) *memberStores {
	s := &memberStores{reg: reg, sessions: store, audit: audit, logger: logger,
		maxOpen: maxOpenMemberBrains, states: map[string]*memberState{}}
	if cfg != nil && cfg.Brain.Enabled {
		bc := cfg.Brain
		s.brainCfg = &bc
	}
	if s.audit == nil {
		s.audit = func(members.Event) {}
	}
	if s.logger == nil {
		s.logger = slog.Default()
	}
	return s
}

// state returns member id's state, creating it in memory.
func (s *memberStores) state(id string) *memberState {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.states[id]
	if st == nil {
		st = &memberState{}
		st.cond = sync.NewCond(&st.openMu)
		s.states[id] = st
	}
	return st
}

func (s *memberStores) snapshot() map[string]*memberState {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]*memberState, len(s.states))
	for id, st := range s.states {
		out[id] = st
	}
	return out
}

func (s *memberStores) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// check returns member p's registry entry when p may use their memory now:
// registered, enabled, not expired, memory on. It changes nothing.
func (s *memberStores) check(p principal.Principal) (members.Member, error) {
	if s == nil || s.reg == nil || !p.IsMember() {
		return members.Member{}, fmt.Errorf("%w: %s", members.ErrNotFound, p.ID)
	}
	m, err := s.reg.Check(p.ID)
	if err != nil {
		return m, err
	}
	if !m.MemoryOn() { // a guest never has memory
		return m, errMemoryDisabled
	}
	return m, nil
}

// active is check, closing a refused member's Brain (once idle).
func (s *memberStores) active(p principal.Principal) (members.Member, error) {
	m, err := s.check(p)
	if err != nil && s != nil && p.IsMember() {
		s.drop(p.ID)
	}
	return m, err
}

// memberDir returns the member's directory, checked to be a real directory
// when it exists (never a symlink planted to point elsewhere).
func (s *memberStores) memberDir(id string) (string, error) {
	dir := s.reg.MemberDir(id)
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return dir, nil
	}
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: %s", members.ErrNotDirectory, id)
	}
	return dir, nil
}

// brainExists reports whether member id has a brain.db (a regular file).
func (s *memberStores) brainExists(id string) bool {
	dir, err := s.memberDir(id)
	if err != nil {
		return false
	}
	info, err := os.Lstat(filepath.Join(dir, memberBrainFile))
	return err == nil && info.Mode().IsRegular()
}

// memberBrainOptions are the options of a member's Brain: the gateway's
// brain config (so migrations see the configured recency weight), no
// recall-events log (that log is in the owner's workspace), no keys in log
// lines, automatic promotion of hot working memory only through
// promoteIdle (within the member's limits), no capacity eviction
// (the member's entry limit is checked before every write, so nothing is
// archived away silently) and a bounded working memory.
func memberBrainOptions(bc config.BrainConfig, promote func(*brain.Brain, brain.Entry, func() error) error) []brain.Option {
	opts := append(brainConfigOptions(bc),
		brain.WithRecallEventsPath(""),
		brain.WithRedactedLogs(),
		brain.WithAutoPromote(false),
		brain.WithMaxLTMEntries(0),
		brain.WithMaxWMEntriesPerUser(memberMaxWorking))
	if bc.AutoPromote && promote != nil {
		opts = append(opts, brain.WithGatedPromotion(promote))
	}
	return opts
}

// acquireBrain returns member p's open Brain, its state and its release.
// The caller must call release exactly once.
func (s *memberStores) acquireBrain(p principal.Principal) (*brain.Brain, members.Member, *memberState, func(), error) {
	m, err := s.active(p)
	if err != nil {
		return nil, m, nil, nil, err
	}
	if s.brainCfg == nil {
		return nil, m, nil, nil, errMemoryOff
	}
	st := s.state(p.ID)
	st.openMu.Lock()
	// An old Brain is still held by calls from before a disable: wait for
	// them; never open a second Brain on the same file.
	for st.doomed {
		st.cond.Wait()
	}
	if s.isClosed() {
		st.openMu.Unlock()
		return nil, m, nil, nil, errStoresClosed
	}
	if st.b == nil {
		// Checked again under the member's lock: a member removed in the
		// meantime never gets a directory or a database.
		if _, err := s.check(p); err != nil {
			st.openMu.Unlock()
			return nil, m, nil, nil, err
		}
		b, err := s.openBrain(p.ID)
		if err != nil {
			st.openMu.Unlock()
			return nil, m, nil, nil, err
		}
		b.RestoreVolatile(st.kept)
		st.b, st.kept = b, nil
	}
	st.refs++
	st.last = time.Now()
	b := st.b
	st.openMu.Unlock()
	s.evict()
	var once sync.Once
	return b, m, st, func() {
		once.Do(func() {
			st.openMu.Lock()
			st.refs--
			if st.refs == 0 {
				if st.doomed {
					s.closeBrain(p.ID, st.b)
					st.b, st.doomed = nil, false
				}
				st.cond.Broadcast()
			}
			st.openMu.Unlock()
			s.evict()
		})
	}, nil
}

// openBrain creates the member directory (0700) and opens brain.db.
func (s *memberStores) openBrain(id string) (*brain.Brain, error) {
	dir, err := s.memberDir(id)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if dir, err = s.memberDir(id); err != nil {
		return nil, err
	}
	return brain.New(filepath.Join(dir, memberBrainFile), memberBrainOptions(*s.brainCfg, s.promoteIdle(id))...)
}

// promoteIdle is the gate of a member's automatic promotions: a hot fact
// about to leave working memory is kept for good, as the owner's is, when
// the member may still use their memory and it fits their limits. Under
// the member's write lock, like every write.
func (s *memberStores) promoteIdle(id string) func(*brain.Brain, brain.Entry, func() error) error {
	return func(b *brain.Brain, e brain.Entry, store func() error) error {
		p, err := principal.Member(id)
		if err != nil {
			return err
		}
		st := s.state(id)
		st.writeMu.Lock()
		defer st.writeMu.Unlock()
		mem, err := s.check(p)
		if err != nil {
			return err
		}
		m := &memberBrain{s: s, p: p}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := m.checkLTM(ctx, b, mem, []string{e.Key}, []string{e.Value}); err != nil {
			return err
		}
		if err := store(); err != nil {
			return err
		}
		m.recordWrite(ctx, "brain.promote", len(e.Key)+len(e.Value))
		return nil
	}
}

// evict closes idle Brains, least recently used first, until at most
// maxOpen are open. Brains in use are never closed here.
func (s *memberStores) evict() {
	sts := s.snapshot()
	type idle struct {
		id   string
		last time.Time
	}
	open, idles := 0, []idle{}
	for id, st := range sts {
		st.openMu.Lock()
		if st.b != nil {
			open++
			if st.refs == 0 && !st.doomed {
				idles = append(idles, idle{id, st.last})
			}
		}
		st.openMu.Unlock()
	}
	if open <= s.maxOpen {
		return
	}
	sort.Slice(idles, func(i, j int) bool { return idles[i].last.Before(idles[j].last) })
	for _, c := range idles {
		if open <= s.maxOpen {
			return
		}
		st := sts[c.id]
		st.openMu.Lock()
		if st.b != nil && st.refs == 0 && !st.doomed {
			kept := st.b.TakeVolatile()
			s.closeBrain(c.id, st.b)
			st.b, st.kept = nil, kept
			open--
		}
		st.openMu.Unlock()
	}
}

// drop closes member id's Brain: at once when idle, else when released.
func (s *memberStores) drop(id string) {
	s.mu.Lock()
	st := s.states[id]
	s.mu.Unlock()
	if st == nil {
		return
	}
	st.openMu.Lock()
	defer st.openMu.Unlock()
	st.kept = nil
	if st.b == nil {
		return
	}
	if st.refs == 0 {
		s.closeBrain(id, st.b)
		st.b = nil
		return
	}
	st.doomed = true
}

// sweep closes the Brains of members who may no longer use them
// (disabled, expired, removed, memory off). It runs at every member turn
// admission.
func (s *memberStores) sweep() {
	if s == nil || s.reg == nil {
		return
	}
	for id := range s.snapshot() {
		p, err := principal.Member(id)
		if err != nil {
			continue
		}
		if _, err := s.check(p); err != nil {
			s.drop(id)
		}
	}
}

func (s *memberStores) closeBrain(id string, b *brain.Brain) {
	if b == nil {
		return
	}
	if err := b.Close(); err != nil {
		s.logger.Warn("members: closing a member's memory failed", "component", "members", "principal", id, "error", err)
	}
}

// openCount reports how many member Brains are open (tests, status).
func (s *memberStores) openCount() int {
	n := 0
	for _, st := range s.snapshot() {
		st.openMu.Lock()
		if st.b != nil {
			n++
		}
		st.openMu.Unlock()
	}
	return n
}

// Close refuses later calls, waits up to closeWait for calls in flight and
// closes every member Brain. Called at gateway shutdown, after turns have
// drained.
func (s *memberStores) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	deadline := time.Now().Add(closeWait)
	for id, st := range s.snapshot() {
		st.openMu.Lock()
		for st.refs > 0 && time.Now().Before(deadline) {
			st.openMu.Unlock()
			time.Sleep(10 * time.Millisecond)
			st.openMu.Lock()
		}
		if st.refs > 0 {
			s.logger.Warn("members: closing a member's memory with calls still in flight", "component", "members", "principal", id)
		}
		s.closeBrain(id, st.b)
		st.b, st.doomed = nil, false
		st.cond.Broadcast()
		st.openMu.Unlock()
	}
}

// safeErr returns err when its text is safe to show the member (a limit,
// a refusal, a bad name: no host path or OS detail), else a generic error;
// the detail is logged for the owner (review L5).
func (s *memberStores) safeErr(p principal.Principal, op string, err error) error {
	if err == nil {
		return nil
	}
	for _, safe := range []error{members.ErrNoteName, members.ErrNoteNotFound, members.ErrNoteTooLarge,
		members.ErrTooManyNotes, members.ErrStoreFull, members.ErrNoteContent, errMemberBrainFull,
		errMemberBrainTooLong, errMemberBrainOp, errMemberWorkingFull, errMemberScratchFull,
		errMemoryDisabled, errMemoryOff, errStoresClosed} {
		if errors.Is(err, safe) {
			return err
		}
	}
	switch {
	case errors.Is(err, members.ErrDisabled), errors.Is(err, members.ErrExpired), errors.Is(err, members.ErrNotFound):
		return errors.New(memberRefusalText(err))
	}
	s.logger.Warn("members: memory operation failed", "component", "members", "principal", p.ID, "op", op, "error", err)
	return errMemoryFailed
}

// For implements types.MemberStores: the member's own stores, each bound
// to p and checked against the registry on every call. A principal that
// is not a member gets nothing.
func (s *memberStores) For(p principal.Principal) types.MemberView {
	if s == nil || !p.IsMember() {
		return types.MemberView{}
	}
	v := types.MemberView{
		Notes:    &memberNotes{s: s, p: p},
		Messages: &memberMessages{s: s, p: p},
	}
	if s.reminders != nil {
		v.Reminders = s.reminders(p)
	}
	if s.photos != nil {
		v.Photos = s.photos(p)
	}
	if s.skills != nil {
		v.Skills = s.skills(p)
	}
	if s.brainCfg != nil {
		v.Brain = &memberBrain{s: s, p: p}
	}
	if s.embed != nil {
		v.Meaning = &memberMeaning{s: s, p: p}
	}
	return v
}

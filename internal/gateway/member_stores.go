package gateway

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"conduit/internal/brain"
	"conduit/internal/config"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/sessions"
	"conduit/internal/tools/types"
)

// Member stores (multi-user design 5.2, phase 2). Each household member
// has their own files under <data_dir>/members/<id>/: notes/, profile.md
// and brain.db (their own database, same brain.New and migrations as the
// owner's, recency weight included). This file opens and closes members'
// Brains; member_brain.go and member_memory.go bind them, the notes and
// the member's session search to one principal.
//
// Every access checks the registry first (members.Store.Check), so a
// member disabled or removed with `conduit member` loses their memory at
// the next call, and their open Brain is closed as soon as no call holds
// it. Brains are opened lazily, at most maxOpenMemberBrains stay open
// when idle (least recently used closed first), and Close shuts them all
// at gateway shutdown. A gateway whose registry lists no member never
// opens, creates or reads anything here (NULL-1).

// memberBrainFile is a member's Brain database inside the member directory.
const memberBrainFile = "brain.db"

// maxOpenMemberBrains bounds the idle member Brains kept open.
const maxOpenMemberBrains = 8

// errMemoryOff is returned when the gateway's brain config is off: members
// then have notes and conversation search, but no Brain.
var errMemoryOff = errors.New("memory (Brain) is not enabled on this gateway")

// errStoresClosed is returned after shutdown.
var errStoresClosed = errors.New("member stores are closed")

type openBrain struct {
	b      *brain.Brain
	refs   int
	last   time.Time
	doomed bool // closed when the last call releases it
}

type memberStores struct {
	reg      *members.Store
	sessions *sessions.Store
	audit    func(members.Event)
	logger   *slog.Logger
	// brainCfg is the gateway's brain config; nil = Brain off for members.
	brainCfg *config.BrainConfig
	maxOpen  int

	mu     sync.Mutex
	open   map[string]*openBrain
	closed bool
}

// newMemberStores returns the member stores of the gateway. reg may be nil
// (no members support): every member is then refused.
func newMemberStores(cfg *config.Config, reg *members.Store, store *sessions.Store, audit func(members.Event), logger *slog.Logger) *memberStores {
	s := &memberStores{reg: reg, sessions: store, audit: audit, logger: logger,
		maxOpen: maxOpenMemberBrains, open: map[string]*openBrain{}}
	if cfg != nil && cfg.Brain.Enabled {
		bc := cfg.Brain
		s.brainCfg = &bc
	}
	if s.audit == nil {
		s.audit = func(members.Event) {}
	}
	return s
}

// active returns member p's registry entry when p may act now. A refused
// member's open Brain is closed (once idle).
func (s *memberStores) active(p principal.Principal) (members.Member, error) {
	if s == nil || s.reg == nil || !p.IsMember() {
		return members.Member{}, fmt.Errorf("%w: %s", members.ErrNotFound, p.ID)
	}
	m, err := s.reg.Check(p.ID)
	if err != nil {
		s.drop(p.ID)
		return members.Member{}, err
	}
	return m, nil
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
// recall-events log (that log is in the owner's workspace), no automatic
// promotion of working memory and an LTM capacity of the member's entry
// limit, which writes check first so nothing is evicted silently.
func memberBrainOptions(bc config.BrainConfig, lim members.Limits) []brain.Option {
	opts := brainConfigOptions(bc)
	return append(opts,
		brain.WithRecallEventsPath(""),
		brain.WithAutoPromote(false),
		brain.WithMaxLTMEntries(lim.Effective().MaxBrainEntries))
}

// acquireBrain returns member p's open Brain and its release. The caller
// must call release exactly once.
func (s *memberStores) acquireBrain(p principal.Principal) (*brain.Brain, members.Member, func(), error) {
	m, err := s.active(p)
	if err != nil {
		return nil, m, nil, err
	}
	if s.brainCfg == nil {
		return nil, m, nil, errMemoryOff
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, m, nil, errStoresClosed
	}
	e := s.open[p.ID]
	if e == nil {
		dir, err := s.memberDir(p.ID)
		if err != nil {
			return nil, m, nil, err
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, m, nil, err
		}
		if dir, err = s.memberDir(p.ID); err != nil {
			return nil, m, nil, err
		}
		b, err := brain.New(filepath.Join(dir, memberBrainFile), memberBrainOptions(*s.brainCfg, m.Limits)...)
		if err != nil {
			return nil, m, nil, fmt.Errorf("open memory: %w", err)
		}
		e = &openBrain{b: b}
		s.open[p.ID] = e
	}
	e.refs++
	e.last = time.Now()
	s.evictLocked()
	var once sync.Once
	return e.b, m, func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			e.refs--
			if e.doomed && e.refs == 0 {
				s.closeBrain(p.ID, e)
			}
			s.evictLocked()
		})
	}, nil
}

// evictLocked closes idle Brains, least recently used first, until at
// most maxOpen are open. Brains in use are never closed here.
func (s *memberStores) evictLocked() {
	if len(s.open) <= s.maxOpen {
		return
	}
	ids := make([]string, 0, len(s.open))
	for id, e := range s.open {
		if e.refs == 0 {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return s.open[ids[i]].last.Before(s.open[ids[j]].last) })
	for _, id := range ids {
		if len(s.open) <= s.maxOpen {
			return
		}
		e := s.open[id]
		delete(s.open, id)
		s.closeBrain(id, e)
	}
}

// drop closes member id's Brain (at once when idle, else when released).
func (s *memberStores) drop(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.open[id]
	if e == nil {
		return
	}
	delete(s.open, id)
	if e.refs == 0 {
		s.closeBrain(id, e)
		return
	}
	e.doomed = true
}

// sweep closes the Brains of members who may no longer act (disabled,
// expired, removed). It runs at every member turn admission.
func (s *memberStores) sweep() {
	if s == nil || s.reg == nil {
		return
	}
	s.mu.Lock()
	ids := make([]string, 0, len(s.open))
	for id := range s.open {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	for _, id := range ids {
		if _, err := s.reg.Check(id); err != nil {
			s.drop(id)
		}
	}
}

func (s *memberStores) closeBrain(id string, e *openBrain) {
	if err := e.b.Close(); err != nil && s.logger != nil {
		s.logger.Warn("members: closing a member's memory failed", "component", "members", "principal", id, "error", err)
	}
}

// openCount reports how many member Brains are open (tests, status).
func (s *memberStores) openCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.open)
}

// Close closes every member Brain; later calls are refused. Called at
// gateway shutdown, after turns have drained.
func (s *memberStores) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for id, e := range s.open {
		delete(s.open, id)
		s.closeBrain(id, e)
	}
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
	if s.brainCfg != nil {
		v.Brain = &memberBrain{s: s, p: p}
	}
	return v
}

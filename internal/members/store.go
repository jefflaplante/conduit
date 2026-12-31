package members

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Refusal reasons returned by Store.Check (errors.Is-comparable).
var (
	ErrDisabled   = errors.New("member is disabled")
	ErrExpired    = errors.New("member has expired")
	ErrUnreadable = errors.New("members registry cannot be read")
)

// Store is the gateway's live, read-only view of the registry plus the
// in-memory and on-disk accounting of member usage. All methods are safe
// for concurrent use. A nil *Store has no members.
type Store struct {
	root string // data directory
	now  func() time.Time

	mu      sync.Mutex
	stamp   fileStamp
	file    *File
	loadErr error
	// gen changes whenever the registry file is seen to change
	// (Generation).
	gen uint64

	usage usageState

	remindersMu sync.Mutex // reminders.json files (reminders.go)

	skillsMu   sync.Mutex // guards the two below (shared_skills.go)
	skills     []SharedSkill
	skillsRead bool
}

type fileStamp struct {
	exists bool
	mod    time.Time
	size   int64
}

// NewStore returns a store over <dataRoot>/members. It reads nothing and
// creates nothing until asked.
func NewStore(dataRoot string) *Store {
	return &Store{root: dataRoot, now: time.Now, usage: newUsageState()}
}

// SetClock replaces the time source (tests).
func (s *Store) SetClock(now func() time.Time) {
	s.mu.Lock()
	s.now = now
	s.mu.Unlock()
}

func (s *Store) clock() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now()
}

// DataRoot returns the data directory the store was opened on.
func (s *Store) DataRoot() string { return s.root }

// Root returns the members directory.
func (s *Store) Root() string { return Dir(s.root) }

// MemberDir returns the directory of member id.
func (s *Store) MemberDir(id string) string { return filepath.Join(Dir(s.root), id) }

// current returns the registry, re-reading the file when it changed on
// disk. Callers hold s.mu.
func (s *Store) currentLocked() (*File, error) {
	path := Path(s.root)
	var st fileStamp
	info, err := os.Stat(path)
	switch {
	case err == nil:
		st = fileStamp{exists: true, mod: info.ModTime(), size: info.Size()}
	case errors.Is(err, os.ErrNotExist):
		st = fileStamp{}
	default:
		s.file, s.loadErr, s.stamp = nil, fmt.Errorf("%w: %v", ErrUnreadable, err), fileStamp{exists: true}
		return nil, s.loadErr
	}
	if s.file != nil && st == s.stamp {
		return s.file, nil
	}
	if s.loadErr != nil && st == s.stamp {
		return nil, s.loadErr
	}
	s.stamp = st
	s.gen++
	if !st.exists {
		s.file, s.loadErr = &File{Version: fileVersion}, nil
		return s.file, nil
	}
	f, err := Load(path)
	if err != nil {
		s.file, s.loadErr = nil, fmt.Errorf("%w: %v", ErrUnreadable, err)
		return nil, s.loadErr
	}
	s.file, s.loadErr = f, nil
	return f, nil
}

// Any reports whether the install has or had members (a removed member's
// sessions still exist), or might: an unreadable registry counts as yes,
// so member-session filters fail closed.
func (s *Store) Any() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.currentLocked()
	if err != nil {
		return true
	}
	return len(f.Members) > 0 || len(f.Removed) > 0
}

// Lookup returns member id from the current registry.
func (s *Store) Lookup(id string) (Member, error) {
	if s == nil {
		return Member{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.currentLocked()
	if err != nil {
		return Member{}, err
	}
	m, ok := f.Get(id)
	if !ok {
		return Member{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	return m, nil
}

// Check returns member id if it may act now, else why not (ErrNotFound,
// ErrDisabled, ErrExpired or ErrUnreadable).
func (s *Store) Check(id string) (Member, error) {
	m, err := s.Lookup(id)
	if err != nil {
		return Member{}, err
	}
	now := s.clock()
	if m.DisabledAt != nil {
		return m, fmt.Errorf("%w: %s", ErrDisabled, id)
	}
	if !m.Active(now) {
		return m, fmt.Errorf("%w: %s", ErrExpired, id)
	}
	return m, nil
}

// Active returns the members who may act now, none when the registry
// cannot be read.
func (s *Store) Active() []Member {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.currentLocked()
	if err != nil {
		return nil
	}
	now := s.now()
	var out []Member
	for _, m := range f.Members {
		if m.Active(now) {
			out = append(out, m)
		}
	}
	return out
}

// Generation returns a number that changes whenever the registry file is
// seen to change (a grant, a switch, a disable in the CLI), so a periodic
// caller can tell when to recompute what a member is shown. It reads the
// file's stamp, like every other check. A nil store is generation 0.
func (s *Store) Generation() uint64 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.currentLocked()
	return s.gen
}

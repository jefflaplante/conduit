package surface

// Persister keeps session surfaces (the canvas and the pinned widgets)
// across a gateway restart. The store stays the working copy; the persister
// is written after every applied op and read once, when a session the store
// does not hold is first asked for.
type Persister interface {
	// SaveSurface replaces what is kept for the session.
	SaveSurface(sessionKey string, snapshot *Op) error
	// LoadSurface returns what is kept for the session, or nil.
	LoadSurface(sessionKey string) (*Op, error)
	// DeleteSurface forgets the session.
	DeleteSurface(sessionKey string) error
}

// SetPersister makes the store keep its sessions with p. Call it before
// the store is used.
func (s *Store) SetPersister(p Persister) {
	s.mu.Lock()
	s.persist = p
	s.mu.Unlock()
}

// snapshotLocked is the session's whole surface as one op.
func (s *Store) snapshotLocked(st *sessionState) *Op {
	op := &Op{Op: OpSnapshot, Rev: st.rev}
	if st.canvas != nil {
		c := *st.canvas
		op.Canvas = &c
	}
	for _, id := range s.widgetIDs(st) {
		w := *st.widgets[id]
		op.Widgets = append(op.Widgets, &w)
	}
	return op
}

// saveLocked writes the session through to the persister. A session with
// nothing on it is forgotten instead. Failures are the persister's to
// report: the in-memory surface is still right.
func (s *Store) saveLocked(sessionKey string, st *sessionState) {
	if s.persist == nil {
		return
	}
	if st.canvas == nil && len(st.widgets) == 0 {
		_ = s.persist.DeleteSurface(sessionKey)
		return
	}
	_ = s.persist.SaveSurface(sessionKey, s.snapshotLocked(st))
}

// loadLocked fills a newly made session state from the persister. What was
// saved is validated again, since the schema may have changed since: a
// canvas or widget that no longer validates is left out.
func (s *Store) loadLocked(sessionKey string, st *sessionState) {
	if s.persist == nil {
		return
	}
	saved, err := s.persist.LoadSurface(sessionKey)
	if err != nil || saved == nil {
		return
	}
	if saved.Canvas != nil && saved.Canvas.Root != nil {
		if _, err := Validate(saved.Canvas.Root, s.lim); err == nil {
			c := *saved.Canvas
			st.canvas = &c
		}
	}
	for _, w := range saved.Widgets {
		if w == nil || !ValidID(w.ID) || len(st.widgets) >= s.lim.MaxWidgets {
			continue
		}
		if _, err := Validate(w.Root, s.lim); err != nil {
			continue
		}
		copy := *w
		st.widgets[w.ID] = &copy
	}
	if st.canvas == nil && len(st.widgets) == 0 {
		return
	}
	// Carry on from the saved revision, so an op after the restart is
	// newer than anything a client saw before it.
	st.rev = saved.Rev
	if st.rev == 0 {
		st.rev = 1
	}
	s.reindexActions(st)
}

// lookupLocked returns the session's state, loading it from the persister
// when the store does not hold it. ok is false for a session with nothing
// on it anywhere; no state is kept for such a session.
func (s *Store) lookupLocked(sessionKey string) (*sessionState, bool) {
	if st, ok := s.sessions[sessionKey]; ok {
		return st, true
	}
	if s.persist == nil || sessionKey == "" {
		return nil, false
	}
	st := s.state(sessionKey) // loads
	if st.rev == 0 && st.canvas == nil && len(st.widgets) == 0 {
		delete(s.sessions, sessionKey)
		return nil, false
	}
	return st, true
}

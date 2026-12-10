package sessions

// SetTranscriptResetHook installs fn, called after a session's stored
// transcript lost messages: ClearSessionMessages (/reset, /new, /goodbye)
// and ApplyCompaction. The gateway uses it to start a new transcript epoch
// for a synced thread, so a client paging the old transcript is told to
// reset. fn runs on the caller's goroutine after the change is committed;
// nil removes it. Unset, the cost is one atomic load.
func (s *Store) SetTranscriptResetHook(fn func(sessionKey string)) {
	if fn == nil {
		s.transcriptReset.Store(nil)
		return
	}
	s.transcriptReset.Store(&fn)
}

func (s *Store) notifyTranscriptReset(sessionKey string) {
	if fn := s.transcriptReset.Load(); fn != nil {
		(*fn)(sessionKey)
	}
}

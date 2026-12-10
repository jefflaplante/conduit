package threads

import (
	"context"
	"time"
)

// Coverage is the state of a thread a memo (or its progress) is of. It is
// read from the session's message rows, not from sessions.updated_at, so
// session bookkeeping that writes no message (activity marks, context
// updates) does not invalidate a memo, while any message written,
// removed or rewritten does: the row count, the highest rowid and the
// total content length change. The epoch moves on a transcript reset or a
// compaction, and the archive time on unarchive and archive again.
type Coverage struct {
	Epoch      int64
	Messages   int   // message rows of the session (any role)
	LastRowID  int64 // highest message rowid
	Chars      int64 // total content length (characters)
	ArchivedAt time.Time
}

// Equal reports whether a and b are the same state.
func (a Coverage) Equal(b Coverage) bool {
	return a.Epoch == b.Epoch && a.Messages == b.Messages && a.LastRowID == b.LastRowID && a.Chars == b.Chars &&
		sameTime(a.ArchivedAt, b.ArchivedAt)
}

// coverageIn reads t's coverage (on the session_key index).
func coverageIn(ctx context.Context, q querier, t Thread) (Coverage, error) {
	c := Coverage{Epoch: t.Epoch, ArchivedAt: t.ArchivedAt}
	err := q.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(rowid), 0), COALESCE(SUM(LENGTH(content)), 0)
		FROM messages WHERE session_key = ?`, t.SessionKey).Scan(&c.Messages, &c.LastRowID, &c.Chars)
	return c, err
}

// CoverageOf returns t's coverage now.
func (s *Store) CoverageOf(ctx context.Context, t Thread) (Coverage, error) {
	return coverageIn(ctx, s.db, t)
}

// TranscriptSize returns the number and total content length of the
// session's user and assistant messages, without loading them.
func (s *Store) TranscriptSize(ctx context.Context, sessionKey string) (int, int64, error) {
	var n int
	var chars int64
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(LENGTH(content)), 0) FROM messages
		WHERE session_key = ? AND role IN ('user', 'assistant')`, sessionKey).Scan(&n, &chars)
	return n, chars, err
}

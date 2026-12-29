package sessions

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"

	"conduit/internal/database"
)

// A household member's long conversation is summarised beside its messages,
// not over them: the owner's compaction deletes what it summarised, a
// member's messages all stay stored and searchable. The summary covers the
// session's messages up to and including one message, and lives in the
// session's context, so it goes with the session and with a reset.
const (
	ContextMemberSummary      = "member_summary"
	ContextMemberSummaryUpto  = "member_summary_upto"
	ContextMemberSummaryCount = "member_summary_count"
)

// MemberSummary is a session's summary of its older messages.
type MemberSummary struct {
	Text  string
	Upto  string // id of the last message it covers
	Count int    // messages it covers
}

// MemberSummaryOf returns session's summary; ok is false without one.
func MemberSummaryOf(session *Session) (MemberSummary, bool) {
	if session == nil {
		return MemberSummary{}, false
	}
	s := MemberSummary{Text: session.Context[ContextMemberSummary], Upto: session.Context[ContextMemberSummaryUpto]}
	s.Count, _ = strconv.Atoi(session.Context[ContextMemberSummaryCount])
	return s, s.Text != "" && s.Upto != ""
}

// SaveMemberSummary stores next as sessionKey's summary if the one stored
// still ends at prevUpto ("" = none) and next's last message still exists;
// else it changes nothing and returns false (the conversation was reset or
// summarised meanwhile). It leaves updated_at alone: it is not activity.
func (s *Store) SaveMemberSummary(sessionKey, prevUpto string, next MemberSummary) (bool, error) {
	if next.Text == "" || next.Upto == "" {
		return false, errors.New("member summary: empty")
	}
	var saved int64
	err := database.RetryOnBusy(5, func() error {
		res, err := s.db.Exec(`
			UPDATE sessions
			SET context = json_set(context, '$.`+ContextMemberSummary+`', ?, '$.`+ContextMemberSummaryUpto+`', ?, '$.`+ContextMemberSummaryCount+`', ?)
			WHERE key = ?
			  AND COALESCE(json_extract(context, '$.`+ContextMemberSummaryUpto+`'), '') = ?
			  AND EXISTS (SELECT 1 FROM messages WHERE id = ? AND session_key = ?)`,
			next.Text, next.Upto, strconv.Itoa(next.Count), sessionKey, prevUpto, next.Upto, sessionKey)
		if err != nil {
			return err
		}
		saved, err = res.RowsAffected()
		return err
	})
	if err != nil {
		return false, fmt.Errorf("save member summary: %w", err)
	}
	return saved > 0, nil
}

// clearMemberSummary drops sessionKey's summary with the messages it was
// made from. A session without one is not written.
func (s *Store) clearMemberSummary(sessionKey string) error {
	return database.RetryOnBusy(5, func() error {
		_, err := s.db.Exec(`
			UPDATE sessions
			SET context = json_remove(context, '$.`+ContextMemberSummary+`', '$.`+ContextMemberSummaryUpto+`', '$.`+ContextMemberSummaryCount+`')
			WHERE key = ? AND json_extract(context, '$.`+ContextMemberSummaryUpto+`') IS NOT NULL`, sessionKey)
		return err
	})
}

// HasMessage reports whether sessionKey holds message id.
func (s *Store) HasMessage(sessionKey, id string) (bool, error) {
	var one int
	err := s.db.QueryRow(`SELECT 1 FROM messages WHERE id = ? AND session_key = ?`, id, sessionKey).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

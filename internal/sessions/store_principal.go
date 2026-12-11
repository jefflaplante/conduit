package sessions

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"conduit/internal/database"
	"conduit/internal/principal"

	"github.com/google/uuid"
)

// ContextPrincipal is the session-context key holding the session's
// principal ID (multi-user design, phase 0). It is written once, by the
// gateway's turn runner, from the principal resolved at ingress
// (StampSessionPrincipal), and read by paths that have no ingress of their
// own (wakes, restart resumes). The generic setters refuse it, so no
// command, tool or client field can rewrite who a session belongs to.
const ContextPrincipal = principal.SessionContextKey

// errPrincipalKey is returned by the generic context setters for
// ContextPrincipal.
var errPrincipalKey = fmt.Errorf("session context key %q is set only by the gateway (StampSessionPrincipal)", ContextPrincipal)

// StampSessionPrincipal records id as the session's principal unless one is
// recorded already (json_insert never overwrites), and returns the
// principal the session holds afterwards. It does not touch updated_at:
// recording who a session belongs to is not activity. id must be a valid
// principal ID.
func (s *Store) StampSessionPrincipal(sessionKey, id string) (string, error) {
	if _, err := principal.Parse(id); err != nil {
		return "", err
	}
	var stored sql.NullString
	err := database.RetryOnBusy(5, func() error {
		if _, err := s.db.Exec(`
			UPDATE sessions
			SET context = json_insert(context, '$.' || ?, ?)
			WHERE key = ?
		`, ContextPrincipal, id, sessionKey); err != nil {
			return err
		}
		return s.db.QueryRow(`SELECT json_extract(context, '$.' || ?) FROM sessions WHERE key = ?`,
			ContextPrincipal, sessionKey).Scan(&stored)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("session not found: %s", sessionKey)
	}
	if err != nil {
		return "", fmt.Errorf("failed to record session principal: %w", err)
	}
	if !stored.Valid {
		return "", fmt.Errorf("session %s: principal not recorded (context is not a JSON object)", sessionKey)
	}
	return stored.String, nil
}

// memberContextCond is an SQL condition, true when the session context
// column col records a member principal ("m_..."). A context that is not
// valid JSON is not a member's.
func memberContextCond(col string) string {
	return `(CASE WHEN json_valid(` + col + `) THEN COALESCE(json_extract(` + col + `, '$.principal'), '') ELSE '' END LIKE 'm\_%' ESCAPE '\')`
}

// MemberContextSQL is memberContextCond for callers outside the store
// (maintenance's human session retention): the owner tools' rule, so a
// session with no principal stamp is the owner's.
func MemberContextSQL(col string) string { return memberContextCond(col) }

// MemberSessionKeys returns the keys of every session recorded as a
// household member's (multi-user phase 1). The owner's search and session
// tools leave these out; with no members it is empty.
func (s *Store) MemberSessionKeys() (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT key FROM sessions WHERE ` + memberContextCond("context"))
	if err != nil {
		return nil, fmt.Errorf("list member sessions: %w", err)
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out[k] = true
	}
	return out, rows.Err()
}

// IsMemberSession reports whether session is recorded as a member's.
func IsMemberSession(session *Session) bool {
	if session == nil {
		return false
	}
	p, err := principal.Parse(session.Context[ContextPrincipal])
	return err == nil && p.IsMember()
}

// GetOrCreatePrincipalSession is GetOrCreateSession for a chat whose
// principal is known (multi-user phase 1): it returns the chat's latest
// session recorded for principalID (or, when allowUnrecorded, recorded for
// nobody yet, which is every session from before principals existed), and
// otherwise creates a new session stamped with principalID. A chat moved
// from one principal to another therefore starts a fresh session; the old
// one keeps its stamped principal and is never reused for the new one.
func (s *Store) GetOrCreatePrincipalSession(userID, channelID, principalID string, allowUnrecorded bool) (*Session, error) {
	if _, err := principal.Parse(principalID); err != nil {
		return nil, err
	}
	var key string
	err := database.RetryOnBusy(5, func() error {
		return s.db.QueryRow(`
			SELECT key FROM sessions
			WHERE user_id = ? AND channel_id = ? AND substr(key, 1, 6) != 'topic_'
			  AND (CASE WHEN json_valid(context) THEN json_extract(context, '$.`+ContextPrincipal+`') ELSE NULL END = ?
			       OR (? AND (CASE WHEN json_valid(context) THEN json_extract(context, '$.`+ContextPrincipal+`') ELSE NULL END) IS NULL))
			ORDER BY updated_at DESC
			LIMIT 1
		`, userID, channelID, principalID, allowUnrecorded).Scan(&key)
	})
	if err == nil {
		return s.GetSession(key)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("find %s session: %w", principalID, err)
	}
	key = fmt.Sprintf("%s_%s_%s", channelID, userID, uuid.New().String()[:8])
	session, err := s.GetOrCreateSessionByKey(key, userID, channelID)
	if err != nil {
		return nil, err
	}
	if _, err := s.StampSessionPrincipal(session.Key, principalID); err != nil {
		return nil, err
	}
	return s.GetSession(session.Key)
}

// SetHasMembers installs the check that tells the owner-facing queries
// whether members' sessions can exist (the gateway: its members registry
// lists, or listed, anyone). With it answering false they run exactly
// their old SQL.
func (s *Store) SetHasMembers(f func() bool) {
	if f == nil {
		s.hasMembers.Store(nil)
		return
	}
	s.hasMembers.Store(&f)
}

// filterMembers reports whether owner-facing queries must leave members'
// sessions out.
func (s *Store) filterMembers() bool {
	f := s.hasMembers.Load()
	return f == nil || (*f)()
}

// ListOwnerSessions is ListActiveSessions for the owner's tools
// (SessionsList, briefings): members' sessions are left out in SQL, before
// LIMIT, once the install has members.
func (s *Store) ListOwnerSessions(limit int) ([]Session, error) {
	if !s.filterMembers() {
		return s.ListActiveSessions(limit)
	}
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.Query(`
		SELECT key, user_id, channel_id, created_at, updated_at, message_count, context
		FROM sessions
		WHERE NOT `+memberContextCond("context")+`
		ORDER BY updated_at DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to query active sessions: %w", err)
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var session Session
		var contextJSON string
		if err := rows.Scan(&session.Key, &session.UserID, &session.ChannelID, &session.CreatedAt,
			&session.UpdatedAt, &session.MessageCount, &contextJSON); err != nil {
			return nil, fmt.Errorf("failed to scan session: %w", err)
		}
		if err := json.Unmarshal([]byte(contextJSON), &session.Context); err != nil {
			session.Context = make(map[string]string)
		}
		out = append(out, session)
	}
	return out, rows.Err()
}

// PrincipalSessionKeys returns the keys of the sessions recorded for
// principalID.
func (s *Store) PrincipalSessionKeys(principalID string) ([]string, error) {
	rows, err := s.db.Query(`SELECT key FROM sessions WHERE CASE WHEN json_valid(context)
		THEN json_extract(context, '$.`+ContextPrincipal+`') ELSE NULL END = ?`, principalID)
	if err != nil {
		return nil, fmt.Errorf("list %s sessions: %w", principalID, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

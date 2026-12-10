package sessions

import (
	"database/sql"
	"errors"
	"fmt"

	"conduit/internal/database"
	"conduit/internal/principal"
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

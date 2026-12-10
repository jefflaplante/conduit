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

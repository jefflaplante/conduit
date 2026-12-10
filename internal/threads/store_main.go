package threads

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"
)

// Main and the home sessions it replaces (review M2).
//
// Before thread sync each device kept its own "main" conversation: the home
// session of its token's chat (channel "tui_<client name>"). When a
// principal first syncs, Main becomes the most recently active of those
// home sessions (sessions with messages first), whichever device connects
// first, and every other one with messages becomes an ordinary thread, so no
// device's old conversation disappears. Once Main exists it is never chosen
// again; it only follows its chat's topic pointer.

// Home is a home chat session found by HomeSessions.
type Home struct {
	SessionKey   string
	UserID       string
	ChannelID    string
	MessageCount int
	UpdatedAt    time.Time
}

// HomeSessions lists the principal's WebSocket/TUI home chat sessions:
// channel exactly "tui_<user>", not a topic's, recorded for principalID or,
// when not recorded, of the user identity (the connecting device's own
// home, from before principals were recorded). Sessions with messages come
// first, then the most recently active. Telegram chats and sessions made by
// session_switch create (channel "tui_<user>_<nanos>") are never homes.
func (s *Store) HomeSessions(ctx context.Context, principalID, identity string) ([]Home, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key, user_id, channel_id, message_count, updated_at FROM sessions
		WHERE channel_id = 'tui_' || user_id AND substr(key, 1, 6) != 'topic_'
		  AND (CASE WHEN json_valid(context) THEN json_extract(context, '$.principal') ELSE NULL END = ?
		       OR ((CASE WHEN json_valid(context) THEN json_extract(context, '$.principal') ELSE NULL END) IS NULL AND user_id = ?))
		ORDER BY message_count > 0 DESC, updated_at DESC, key`, principalID, identity)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Home
	for rows.Next() {
		var h Home
		var updated string
		if err := rows.Scan(&h.SessionKey, &h.UserID, &h.ChannelID, &h.MessageCount, &updated); err != nil {
			return nil, err
		}
		h.UpdatedAt = parseTime(updated)
		out = append(out, h)
	}
	return out, rows.Err()
}

// HomeThreadID is the id a former home session gets as a thread: stable,
// so the same session always maps to the same id.
func HomeThreadID(sessionKey string) string {
	sum := sha256.Sum256([]byte(sessionKey))
	return "t-home-" + hex.EncodeToString(sum[:])[:16]
}

// HomeThread is a former home session registered with Main.
type HomeThread struct {
	SessionKey string
	Title      string
}

// CreateMain creates the principal's Main on sessionKey (home: the chat's
// home session) together with the other former home sessions as threads,
// in one transaction: open while there is room under MaxOpen, archived
// beyond it. A principal that already has Main changes nothing (created
// false). Sessions already registered are skipped.
func (s *Store) CreateMain(ctx context.Context, principalID, sessionKey, home string, others []HomeThread) (Thread, int64, bool, error) {
	if sessionKey == "" {
		return Thread{}, 0, false, ErrInvalid
	}
	rev, created, err := s.change(ctx, principalID, func(tx *sql.Tx, now time.Time) (bool, error) {
		if _, err := getThread(ctx, tx, principalID, MainID); err == nil {
			return false, nil
		} else if !errors.Is(err, ErrNotFound) {
			return false, err
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM threads WHERE session_key = ?`, sessionKey).Scan(&n); err != nil {
			return false, err
		}
		if n > 0 {
			return false, ErrConflict
		}
		stamp := formatTime(now)
		if _, err := tx.ExecContext(ctx, `INSERT INTO threads (id, principal, session_key, home_session_key, main, title,
			title_auto, position, created_at, updated_at) VALUES (?, ?, ?, ?, 1, ?, 0, 0, ?, ?)`,
			MainID, principalID, sessionKey, home, MainTitle, stamp, stamp); err != nil {
			return false, err
		}
		for _, h := range others {
			if h.SessionKey == sessionKey || h.SessionKey == home {
				continue
			}
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM threads WHERE session_key = ?`, h.SessionKey).Scan(&n); err != nil {
				return false, err
			}
			if n > 0 {
				continue
			}
			open, err := openCount(ctx, tx, principalID)
			if err != nil {
				return false, err
			}
			pos, err := nextPosition(ctx, tx, principalID)
			if err != nil {
				return false, err
			}
			var archived, by any
			if open >= MaxOpen {
				// Archived by the gateway, not the user: never deleted
				// by retention unless the user opts it in.
				archived, by, pos = stamp, ArchivedBySystem, 0
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO threads (id, principal, session_key, title, title_auto, position,
				archived_at, archived_by, created_at, updated_at) VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?, ?)`,
				HomeThreadID(h.SessionKey), principalID, h.SessionKey, h.Title, pos, archived, by, stamp, stamp); err != nil {
				return false, err
			}
		}
		return true, nil
	})
	if err != nil {
		return Thread{}, 0, false, err
	}
	t, err := s.Get(ctx, principalID, MainID)
	return t, rev, created, err
}

// Ref is what the gateway keeps in memory per thread session, so a turn of
// a session that is not a thread costs no database read.
type Ref struct {
	Principal string
	ID        string
	Main      bool
	Archived  bool
}

// Index maps every thread's session key to its Ref (Main's home session
// too, when it differs, with Main's Ref).
func (s *Store) Index(ctx context.Context) (map[string]Ref, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT session_key, home_session_key, principal, id, main, archived_at IS NOT NULL FROM threads`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Ref{}
	for rows.Next() {
		var key, home string
		var r Ref
		var main, archived int
		if err := rows.Scan(&key, &home, &r.Principal, &r.ID, &main, &archived); err != nil {
			return nil, err
		}
		r.Main, r.Archived = main != 0, archived != 0
		out[key] = r
		if r.Main && home != "" && home != key {
			if _, taken := out[home]; !taken {
				out[home] = r
			}
		}
	}
	return out, rows.Err()
}

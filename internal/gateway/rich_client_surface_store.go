package gateway

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"conduit/internal/database"
	"conduit/internal/surface"
)

// Session surfaces on disk (surface/persist.go): the canvas and the pinned
// widgets of each session are kept in surface_sessions (migration 17), one
// row per session holding its snapshot as JSON, so they are still there
// after a gateway restart. The surface store reads a row once, when a
// session it does not hold is first asked for.

// surfaceSessionMaxAge is how long a session's surface is kept after it
// last changed. A canvas nobody has touched for this long is not coming
// back; without a limit the table grows with every session ever drawn on.
const surfaceSessionMaxAge = 30 * 24 * time.Hour

type surfaceStore struct {
	db     func() *sql.DB
	logger *slog.Logger
}

func (g *Gateway) surfaceStore() surfaceStore {
	return surfaceStore{logger: g.logger, db: func() *sql.DB {
		if g.sessions == nil {
			return nil
		}
		return g.sessions.DB()
	}}
}

func (s surfaceStore) warn(msg string, args ...any) {
	if s.logger != nil {
		s.logger.Warn(msg, args...)
	}
}

var errNoSurfaceDB = errors.New("the gateway database is not open")

func (s surfaceStore) SaveSurface(sessionKey string, snapshot *surface.Op) error {
	db := s.db()
	if db == nil {
		return errNoSurfaceDB
	}
	raw, err := json.Marshal(snapshot)
	if err == nil {
		_, err = db.Exec(`INSERT INTO surface_sessions (session_key, snapshot, updated_at) VALUES (?, ?, ?)
			ON CONFLICT(session_key) DO UPDATE SET snapshot = excluded.snapshot, updated_at = excluded.updated_at`,
			sessionKey, string(raw), database.FormatStoredTime(time.Now()))
	}
	if err != nil {
		s.warn("surface not saved; it will not survive a restart", "session_key", sessionKey, "error", err)
	}
	return err
}

func (s surfaceStore) LoadSurface(sessionKey string) (*surface.Op, error) {
	db := s.db()
	if db == nil {
		return nil, errNoSurfaceDB
	}
	var raw string
	err := db.QueryRow(`SELECT snapshot FROM surface_sessions WHERE session_key = ?`, sessionKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		s.warn("saved surface not read", "session_key", sessionKey, "error", err)
		return nil, err
	}
	var op surface.Op
	if err := json.Unmarshal([]byte(raw), &op); err != nil {
		// An unreadable row is dropped by the next save or by pruning.
		return nil, nil
	}
	return &op, nil
}

func (s surfaceStore) DeleteSurface(sessionKey string) error {
	db := s.db()
	if db == nil {
		return errNoSurfaceDB
	}
	_, err := db.Exec(`DELETE FROM surface_sessions WHERE session_key = ?`, sessionKey)
	return err
}

// prune deletes surfaces that have not changed for surfaceSessionMaxAge.
func (s surfaceStore) prune() (int64, error) {
	db := s.db()
	if db == nil {
		return 0, errNoSurfaceDB
	}
	cutoff := database.FormatStoredTime(time.Now().Add(-surfaceSessionMaxAge))
	res, err := db.Exec(`DELETE FROM surface_sessions WHERE updated_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// mediaIDs returns the ids of the images every saved surface shows. Any
// read or decode error is returned: the media sweep then deletes nothing.
func (s surfaceStore) mediaIDs() ([]string, error) {
	db := s.db()
	if db == nil {
		return nil, nil
	}
	rows, err := db.Query(`SELECT snapshot FROM surface_sessions`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var op surface.Op
		if err := json.Unmarshal([]byte(raw), &op); err != nil {
			return nil, fmt.Errorf("saved surface: %w", err)
		}
		if op.Canvas != nil {
			ids = append(ids, surface.MediaIDs(op.Canvas.Root)...)
		}
		for _, w := range op.Widgets {
			if w != nil {
				ids = append(ids, surface.MediaIDs(w.Root)...)
			}
		}
	}
	return ids, rows.Err()
}

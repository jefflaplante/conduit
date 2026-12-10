package threads

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// Paged reads of a thread's transcript (Phase 2). Pages are cut by keyset
// on (timestamp, rowid), the order the session store reads messages in, from
// an anchor message named by id: rowids are not stable across VACUUM and a
// compaction summary is stored with an older timestamp than its insertion,
// but an id stays the same for the life of the row. Only user and assistant
// rows are read; tool and system rows are never sent to clients.

// ErrAnchorGone means the anchor message no longer exists (compacted or
// cleared): the client must reset.
var ErrAnchorGone = errors.New("anchor message is gone")

const pageCols = `m.id, m.role, m.content, CAST(m.timestamp AS TEXT), COALESCE(m.metadata, '')`

func scanMessages(rows *sql.Rows) ([]Message, error) {
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		var ts, md string
		if err := rows.Scan(&m.ID, &m.Role, &m.Content, &ts, &md); err != nil {
			return nil, err
		}
		m.Timestamp = parseTime(ts)
		applyMetadata(&m, md)
		out = append(out, m)
	}
	return out, rows.Err()
}

// applyMetadata reads the summary marker and media ids from a message's
// metadata JSON. Unknown or malformed metadata is ignored.
func applyMetadata(m *Message, raw string) {
	if raw == "" || raw == "{}" {
		return
	}
	var md map[string]string
	if json.Unmarshal([]byte(raw), &md) != nil {
		return
	}
	if md[MetadataCompactionSummary] == "true" {
		m.Kind = KindSummary
	}
	if v := md[MetadataMediaIDs]; v != "" {
		m.Media = MediaIDs(v, nil)
	}
}

// Page reads one page of sessionKey's transcript. Messages come back in
// chronological order. more reports whether more messages lie beyond the
// page in the direction read (older for newest/before, newer for after).
// A named anchor that is gone is ErrAnchorGone.
func (s *Store) Page(ctx context.Context, sessionKey string, req PageRequest) (msgs []Message, more bool, err error) {
	req = req.Normalize()
	anchor := req.Before
	if anchor == "" {
		anchor = req.After
	}
	var ts string
	var rowid int64
	if anchor != "" {
		err := s.db.QueryRowContext(ctx, `SELECT CAST(timestamp AS TEXT), rowid FROM messages WHERE id = ? AND session_key = ?`,
			anchor, sessionKey).Scan(&ts, &rowid)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, ErrAnchorGone
		}
		if err != nil {
			return nil, false, err
		}
	}
	const base = `SELECT ` + pageCols + ` FROM messages m WHERE m.session_key = ? AND m.role IN ('user', 'assistant') `
	var rows *sql.Rows
	switch {
	case req.After != "":
		rows, err = s.db.QueryContext(ctx, base+`AND (CAST(m.timestamp AS TEXT) > ? OR (CAST(m.timestamp AS TEXT) = ? AND m.rowid > ?))
			ORDER BY m.timestamp, m.rowid LIMIT ?`, sessionKey, ts, ts, rowid, req.Limit+1)
	case req.Before != "":
		rows, err = s.db.QueryContext(ctx, base+`AND (CAST(m.timestamp AS TEXT) < ? OR (CAST(m.timestamp AS TEXT) = ? AND m.rowid < ?))
			ORDER BY m.timestamp DESC, m.rowid DESC LIMIT ?`, sessionKey, ts, ts, rowid, req.Limit+1)
	default:
		rows, err = s.db.QueryContext(ctx, base+`ORDER BY m.timestamp DESC, m.rowid DESC LIMIT ?`, sessionKey, req.Limit+1)
	}
	if err != nil {
		return nil, false, err
	}
	walk, err := scanMessages(rows)
	if err != nil {
		return nil, false, err
	}
	if len(walk) > req.Limit {
		walk, more = walk[:req.Limit], true
	}
	kept, cut := FitPage(walk, req.MaxBytes)
	more = more || cut
	if req.After == "" {
		Reverse(kept)
	}
	return kept, more, nil
}

// Message reads one user or assistant message of sessionKey whole, up to
// MaxFullMessageBytes.
func (s *Store) Message(ctx context.Context, sessionKey, id string) (Message, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+pageCols+` FROM messages m
		WHERE m.session_key = ? AND m.id = ? AND m.role IN ('user', 'assistant')`, sessionKey, id)
	if err != nil {
		return Message{}, err
	}
	msgs, err := scanMessages(rows)
	if err != nil {
		return Message{}, err
	}
	if len(msgs) == 0 {
		return Message{}, ErrNotFound
	}
	m := msgs[0]
	if c, cut := Cut(m.Content, MaxFullMessageBytes); cut {
		m.Length, m.Content, m.Truncated = len(m.Content), c, true
	}
	return m, nil
}

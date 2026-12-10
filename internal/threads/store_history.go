package threads

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
)

// Paged reads of a thread's transcript (Phase 2).
//
// Two orders exist. Display order is (timestamp, rowid): the order the
// session store reads messages in, in which a compaction summary (stored
// with an older timestamp) sorts before what it precedes. Insertion order
// is rowid: messages are not all written inside the session's turn lock
// (inter-session deliveries, approval notes, restart notices) and AddMessage
// takes its timestamp before it takes the write lock, so a row inserted
// later may carry an earlier timestamp. VACUUM renumbers rowids but keeps
// their order.
//
//   - newest and "before" pages walk display order backwards from the
//     anchor (index idx_messages_session_ts, migration 22);
//   - "after" (catch-up) walks insertion order forwards from the anchor
//     (index idx_messages_session_key, whose entries end in the rowid), so a
//     row inserted after the anchor is never skipped whatever its timestamp.
//
// Anchors are message ids: rowids are not stable across VACUUM. Only user
// and assistant rows are read; tool and system rows never reach clients.

// ErrAnchorGone means the anchor message no longer exists (compacted or
// cleared): the client must reset.
var ErrAnchorGone = errors.New("anchor message is gone")

// pageCols reads the timestamp as stored text: the driver would turn a
// DATETIME column into a time.Time and back into another layout, which
// then compares wrongly with the stored text in the keyset condition.
const pageCols = `m.id, m.role, m.content, CAST(m.timestamp AS TEXT), COALESCE(m.metadata, ''), m.rowid`

func scanMessages(rows *sql.Rows) ([]Message, error) {
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		var ts sql.NullString
		var md string
		if err := rows.Scan(&m.ID, &m.Role, &m.Content, &ts, &md, &m.rowid); err != nil {
			return nil, err
		}
		m.Content = ClientText(m.Content) // byte offsets and lengths as the client counts them
		m.ts = ts.String
		m.Timestamp = parseTime(m.ts)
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

// Page is one page of a transcript.
type Page struct {
	// Messages in display order (oldest first).
	Messages []Message
	// More reports more messages beyond the page in the direction read
	// (older for newest/before, newer for after).
	More bool
	// AfterCursor is the id to send as "after" to get what was written
	// since: the last inserted message of an "after" page, otherwise the
	// thread's last inserted message when read ("" when there is none).
	AfterCursor string
}

// The page queries. INDEXED BY pins the plans (storetest checks them):
// both indexes come from the migrations, so the names always exist.
const (
	pageNewest = `SELECT ` + pageCols + ` FROM messages m INDEXED BY idx_messages_session_ts
		WHERE m.session_key = ? AND m.role IN ('user', 'assistant')
		ORDER BY m.timestamp DESC, m.rowid DESC LIMIT ?`
	pageBefore = `SELECT ` + pageCols + ` FROM messages m INDEXED BY idx_messages_session_ts
		WHERE m.session_key = ? AND m.role IN ('user', 'assistant')
		  AND (m.timestamp, m.rowid) < (?, ?)
		ORDER BY m.timestamp DESC, m.rowid DESC LIMIT ?`
	pageAfter = `SELECT ` + pageCols + ` FROM messages m INDEXED BY idx_messages_session_key
		WHERE m.session_key = ? AND m.rowid > ? AND m.role IN ('user', 'assistant')
		ORDER BY m.rowid LIMIT ?`
	lastInserted = `SELECT m.id FROM messages m INDEXED BY idx_messages_session_key
		WHERE m.session_key = ? AND m.role IN ('user', 'assistant')
		ORDER BY m.rowid DESC LIMIT 1`
)

// PageQueries returns the page statements with sample arguments, for plan
// checks.
func PageQueries() map[string][]any {
	return map[string][]any{
		pageNewest:   {"k", 1},
		pageBefore:   {"k", "t", 1, 1},
		pageAfter:    {"k", 1, 1},
		lastInserted: {"k"},
	}
}

// Page reads one page of sessionKey's transcript. A named anchor that is
// gone is ErrAnchorGone.
func (s *Store) Page(ctx context.Context, sessionKey string, req PageRequest) (Page, error) {
	req = req.Normalize()
	anchor := req.Before
	if anchor == "" {
		anchor = req.After
	}
	var ts sql.NullString
	var rowid int64
	if anchor != "" {
		err := s.db.QueryRowContext(ctx, `SELECT CAST(timestamp AS TEXT), rowid FROM messages WHERE id = ? AND session_key = ?`,
			anchor, sessionKey).Scan(&ts, &rowid)
		if errors.Is(err, sql.ErrNoRows) {
			return Page{}, ErrAnchorGone
		}
		if err != nil {
			return Page{}, err
		}
	}
	var rows *sql.Rows
	var err error
	switch {
	case req.After != "":
		rows, err = s.db.QueryContext(ctx, pageAfter, sessionKey, rowid, req.Limit+1)
	case req.Before != "":
		rows, err = s.db.QueryContext(ctx, pageBefore, sessionKey, ts.String, rowid, req.Limit+1)
	default:
		rows, err = s.db.QueryContext(ctx, pageNewest, sessionKey, req.Limit+1)
	}
	if err != nil {
		return Page{}, err
	}
	walk, err := scanMessages(rows)
	if err != nil {
		return Page{}, err
	}
	var p Page
	if len(walk) > req.Limit {
		walk, p.More = walk[:req.Limit], true
	}
	kept, cut := FitPage(walk, req.MaxBytes)
	p.More = p.More || cut
	if req.After != "" {
		p.AfterCursor = req.After
		if len(kept) > 0 {
			p.AfterCursor = kept[len(kept)-1].ID
		}
		sortDisplay(kept)
	} else {
		Reverse(kept)
		var last string
		err := s.db.QueryRowContext(ctx, lastInserted, sessionKey).Scan(&last)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return Page{}, err
		}
		p.AfterCursor = last
	}
	p.Messages = kept
	return p, nil
}

// sortDisplay sorts messages in display order (timestamp, rowid).
func sortDisplay(msgs []Message) {
	sort.SliceStable(msgs, func(i, j int) bool {
		if msgs[i].ts != msgs[j].ts {
			return msgs[i].ts < msgs[j].ts
		}
		return msgs[i].rowid < msgs[j].rowid
	})
}

// Message reads one user or assistant message of sessionKey: the part
// from byte offset whose encoded size fits maxBytes (at most MaxGetBytes).
// Truncated means more follows: read on from Offset+len(Content).
func (s *Store) Message(ctx context.Context, sessionKey, id string, offset, maxBytes int) (Message, error) {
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
	part, start, length, more := Range(m.Content, offset, maxBytes)
	m.Content, m.Offset = part, start
	if more || start > 0 {
		m.Length = length
	}
	m.Truncated = more
	return m, nil
}

package shared

import (
	"context"
	"fmt"
	"time"

	"conduit/internal/principal"
)

// Relay state (multi-user design 6.3): who muted whom, and each person's
// received messages. A delivered relay is also kept here for its
// recipient, so their agent can read it later (as untrusted text, through
// the Relay tool) without it ever entering their conversation. The inbox
// is bounded per recipient by count and age.

// Inbox bounds.
const (
	InboxKeep   = 50
	InboxMaxAge = 30 * 24 * time.Hour
)

// Message is one received relay.
type Message struct {
	From string    `json:"from"`
	Text string    `json:"text"`
	At   time.Time `json:"at"`
}

// SetMute mutes (on) or unmutes sender for recipient.
func (s *Store) SetMute(ctx context.Context, recipient, sender principal.Principal, on bool, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var err error
	if on {
		_, err = s.db.ExecContext(ctx, `INSERT OR IGNORE INTO relay_mutes (recipient, sender, created_at) VALUES (?, ?, ?)`,
			recipient.ID, sender.ID, fmtTime(now))
	} else {
		_, err = s.db.ExecContext(ctx, `DELETE FROM relay_mutes WHERE recipient = ? AND sender = ?`, recipient.ID, sender.ID)
	}
	return err
}

// Muted reports whether recipient muted sender.
func (s *Store) Muted(ctx context.Context, recipient, sender principal.Principal) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM relay_mutes WHERE recipient = ? AND sender = ?`,
		recipient.ID, sender.ID).Scan(&n)
	return n > 0, err
}

// Mutes lists the senders recipient muted.
func (s *Store) Mutes(ctx context.Context, recipient principal.Principal) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT sender FROM relay_mutes WHERE recipient = ? ORDER BY sender`, recipient.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// AddInbox keeps a delivered message for its recipient and trims the
// recipient's inbox to InboxKeep messages no older than InboxMaxAge.
func (s *Store) AddInbox(ctx context.Context, recipient, sender principal.Principal, text string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // after Commit it is a no-op
	if _, err := tx.ExecContext(ctx, `INSERT INTO relay_inbox (recipient, sender, text, created_at) VALUES (?, ?, ?, ?)`,
		recipient.ID, sender.ID, text, fmtTime(now)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM relay_inbox WHERE recipient = ? AND (created_at < ? OR seq NOT IN
		(SELECT seq FROM relay_inbox WHERE recipient = ? ORDER BY seq DESC LIMIT ?))`,
		recipient.ID, fmtTime(now.Add(-InboxMaxAge)), recipient.ID, InboxKeep); err != nil {
		return err
	}
	return tx.Commit()
}

// Inbox returns recipient's received messages, newest first.
func (s *Store) Inbox(ctx context.Context, recipient principal.Principal, limit int, now time.Time) ([]Message, error) {
	if limit <= 0 || limit > InboxKeep {
		limit = InboxKeep
	}
	rows, err := s.db.QueryContext(ctx, `SELECT sender, text, created_at FROM relay_inbox
		WHERE recipient = ? AND created_at >= ? ORDER BY seq DESC LIMIT ?`,
		recipient.ID, fmtTime(now.Add(-InboxMaxAge)), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Message{}
	for rows.Next() {
		var m Message
		var at string
		if err := rows.Scan(&m.From, &m.Text, &at); err != nil {
			return nil, err
		}
		m.At = parseTime(at)
		out = append(out, m)
	}
	return out, rows.Err()
}

// PurgeResult counts what PurgePrincipal removed.
type PurgeResult struct {
	Items     int // items they wrote (a list's entries included)
	Audiences int // audience entries naming them
	Mutes     int
	Messages  int // relay inbox messages to or from them
}

// PurgePrincipal removes a member from the household space (`conduit
// member remove --purge`): every item they authored (a list they wrote
// goes with all its entries, whoever added them; their entries in other
// people's lists go), their place in every audience, their mutes either
// way and every received message to or from them, in one transaction.
// Items other people shared with them stay, without them.
func (s *Store) PurgePrincipal(ctx context.Context, id string) (PurgeResult, error) {
	if _, err := principal.Member(id); err != nil {
		return PurgeResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PurgeResult{}, err
	}
	defer tx.Rollback() //nolint:errcheck // after Commit it is a no-op
	var r PurgeResult
	exec := func(n *int, q string, args ...any) error {
		res, err := tx.ExecContext(ctx, q, args...)
		if err != nil {
			return fmt.Errorf("purge household space: %w", err)
		}
		c, _ := res.RowsAffected()
		*n += int(c)
		return nil
	}
	steps := []struct {
		n    *int
		q    string
		args []any
	}{
		{&r.Items, `DELETE FROM items WHERE parent_id IN (SELECT id FROM items WHERE author = ? AND parent_id IS NULL)`, []any{id}},
		{&r.Audiences, `DELETE FROM audience WHERE item_id IN (SELECT id FROM items WHERE author = ?)`, []any{id}},
		{&r.Items, `DELETE FROM items WHERE author = ?`, []any{id}},
		{&r.Audiences, `DELETE FROM audience WHERE principal = ?`, []any{id}},
		{&r.Mutes, `DELETE FROM relay_mutes WHERE recipient = ? OR sender = ?`, []any{id, id}},
		{&r.Messages, `DELETE FROM relay_inbox WHERE recipient = ? OR sender = ?`, []any{id, id}},
		{new(int), `DELETE FROM relay_rate WHERE sender = ?`, []any{id}},
	}
	for _, st := range steps {
		if err := exec(st.n, st.q, st.args...); err != nil {
			return PurgeResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return PurgeResult{}, err
	}
	// Nothing of the purged text may stay in the file: secure_delete
	// zeroes freed cells, the FTS index is merged and the database
	// rebuilt, and the WAL is emptied (review L5).
	for _, q := range []string{`INSERT INTO items_fts(items_fts) VALUES ('optimize')`, `VACUUM`, `PRAGMA wal_checkpoint(TRUNCATE)`} {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			return r, fmt.Errorf("purge household space: compact: %w", err)
		}
	}
	return r, nil
}

// AdmitRelay counts one relay request of sender against limit per hour,
// persisted (the owner's counter; a member's is in their usage ledger).
// It reports false, counting nothing, when the limit is reached.
func (s *Store) AdmitRelay(ctx context.Context, sender string, limit int, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback() //nolint:errcheck // after Commit it is a no-op
	if _, err := tx.ExecContext(ctx, `DELETE FROM relay_rate WHERE at < ?`, fmtTime(now.Add(-time.Hour))); err != nil {
		return false, err
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM relay_rate WHERE sender = ?`, sender).Scan(&n); err != nil {
		return false, err
	}
	if n >= limit {
		return false, tx.Commit()
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO relay_rate (sender, at) VALUES (?, ?)`, sender, fmtTime(now)); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// AuthorUsage is one author's share of the household space: counts and
// bytes only, never titles or text.
type AuthorUsage struct {
	Author string `json:"author"`
	Items  int    `json:"items"`
	Bytes  int64  `json:"bytes"`
}

// Usage returns every author's item count and bytes, largest first.
func (s *Store) Usage(ctx context.Context) ([]AuthorUsage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT author, COUNT(*), COALESCE(SUM(bytes), 0) FROM items
		GROUP BY author ORDER BY SUM(bytes) DESC, author`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuthorUsage
	for rows.Next() {
		var u AuthorUsage
		if err := rows.Scan(&u.Author, &u.Items, &u.Bytes); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

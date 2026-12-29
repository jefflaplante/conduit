package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"conduit/internal/database"
	"conduit/internal/ftsquery"
	"conduit/internal/principal"
)

// Member-scoped message search and the purge of a removed member's
// conversations (multi-user design 5.2 and 7, phase 2).

// principalSessionCond is true when the session context column col records
// exactly the principal bound to the following "?" argument.
func principalSessionCond(col string) string {
	return `(CASE WHEN json_valid(` + col + `) THEN json_extract(` + col + `, '$.` + ContextPrincipal + `') ELSE NULL END = ?)`
}

// PrincipalMessage is one message found by SearchPrincipalMessages.
type PrincipalMessage struct {
	ID         string // set by PrincipalMessagesByID only
	SessionKey string
	Role       string
	Content    string
	Timestamp  string
	Score      float64
}

// maxPrincipalSearch bounds one member search.
const maxPrincipalSearch = 50

// SearchPrincipalMessages searches the messages of the sessions recorded
// for member principalID. The principal filter is in the SQL, before
// ranking and LIMIT, so no other principal's message can be returned or
// even counted. The query goes through ftsquery.Build (quoted phrases), so
// FTS syntax in it is matched as text, never interpreted. Only member
// principals are accepted: the owner's search is Store.SearchMessages.
func (s *Store) SearchPrincipalMessages(ctx context.Context, principalID, query string, limit int) ([]PrincipalMessage, error) {
	p, err := principal.Parse(principalID)
	if err != nil || !p.IsMember() {
		return nil, fmt.Errorf("search messages: %q is not a member principal", principalID)
	}
	if limit <= 0 || limit > maxPrincipalSearch {
		limit = maxPrincipalSearch
	}
	fq := s.buildFTSQuery(query)
	if fq == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.session_key, m.role, m.content, CAST(m.timestamp AS TEXT), fts.rank
		FROM messages_fts fts
		JOIN messages m ON fts.message_id = m.id
		JOIN sessions s ON m.session_key = s.key
		WHERE messages_fts MATCH ? AND `+principalSessionCond("s.context")+`
		ORDER BY fts.rank
		LIMIT ?
	`, ftsquery.Column("content", fq), p.ID, limit)
	if err != nil {
		return s.searchPrincipalLIKE(ctx, p.ID, query, limit)
	}
	defer rows.Close()
	var out []PrincipalMessage
	for rows.Next() {
		var m PrincipalMessage
		var ts sql.NullString
		var rank float64
		if err := rows.Scan(&m.SessionKey, &m.Role, &m.Content, &ts, &rank); err != nil {
			return nil, fmt.Errorf("scan message: %w", err)
		}
		m.Timestamp = ts.String
		m.Score = min(1, max(0, -rank/20.0))
		out = append(out, m)
	}
	return out, rows.Err()
}

// searchPrincipalLIKE is the fallback when FTS5 is unavailable; still
// scoped to the principal in SQL.
func (s *Store) searchPrincipalLIKE(ctx context.Context, principalID, query string, limit int) ([]PrincipalMessage, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.session_key, m.role, m.content, CAST(m.timestamp AS TEXT)
		FROM messages m
		JOIN sessions s ON m.session_key = s.key
		WHERE LOWER(m.content) LIKE LOWER(?) ESCAPE '\' AND `+principalSessionCond("s.context")+`
		ORDER BY m.timestamp DESC, m.rowid DESC
		LIMIT ?
	`, "%"+likeEscaper.Replace(strings.TrimSpace(query))+"%", principalID, limit)
	if err != nil {
		return nil, fmt.Errorf("search messages: %w", err)
	}
	defer rows.Close()
	var out []PrincipalMessage
	for rows.Next() {
		var m PrincipalMessage
		var ts sql.NullString
		if err := rows.Scan(&m.SessionKey, &m.Role, &m.Content, &ts); err != nil {
			return nil, fmt.Errorf("scan message: %w", err)
		}
		m.Timestamp = ts.String
		m.Score = s.calculateMessageMatchScore(m.Content, query)
		out = append(out, m)
	}
	return out, rows.Err()
}

// PrincipalMessageIDs returns the ids of the newest limit messages, of the
// person or the assistant, in the sessions recorded for member principalID.
func (s *Store) PrincipalMessageIDs(ctx context.Context, principalID string, limit int) ([]string, error) {
	if p, err := principal.Parse(principalID); err != nil || !p.IsMember() {
		return nil, fmt.Errorf("list messages: %q is not a member principal", principalID)
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.id FROM messages m JOIN sessions s ON m.session_key = s.key
		WHERE m.role IN ('user', 'assistant') AND LENGTH(m.content) >= 20 AND `+principalSessionCond("s.context")+`
		ORDER BY m.rowid DESC LIMIT ?`, principalID, limit)
	if err != nil {
		return nil, fmt.Errorf("list messages: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan message id: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// PrincipalMessagesByID returns those of the messages ids that are in a
// session recorded for member principalID; any other id is left out.
func (s *Store) PrincipalMessagesByID(ctx context.Context, principalID string, ids []string) ([]PrincipalMessage, error) {
	if p, err := principal.Parse(principalID); err != nil || !p.IsMember() {
		return nil, fmt.Errorf("read messages: %q is not a member principal", principalID)
	}
	var out []PrincipalMessage
	for len(ids) > 0 {
		n := min(len(ids), 200)
		args := make([]any, 0, n+1)
		for _, id := range ids[:n] {
			args = append(args, id)
		}
		ids = ids[n:]
		rows, err := s.db.QueryContext(ctx, `
			SELECT m.id, m.session_key, m.role, m.content, CAST(m.timestamp AS TEXT)
			FROM messages m JOIN sessions s ON m.session_key = s.key
			WHERE m.id IN (?`+strings.Repeat(",?", n-1)+`) AND `+principalSessionCond("s.context"), append(args, principalID)...)
		if err != nil {
			return nil, fmt.Errorf("read messages: %w", err)
		}
		for rows.Next() {
			var m PrincipalMessage
			var ts sql.NullString
			if err := rows.Scan(&m.ID, &m.SessionKey, &m.Role, &m.Content, &ts); err != nil {
				rows.Close()
				return nil, fmt.Errorf("scan message: %w", err)
			}
			m.Timestamp = ts.String
			out = append(out, m)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ListPrincipalSessionKeys returns the keys of the sessions recorded for
// member principalID in db (the `conduit member` CLI, which has no Store).
func ListPrincipalSessionKeys(ctx context.Context, db *sql.DB, principalID string) ([]string, error) {
	p, err := principal.Parse(principalID)
	if err != nil || !p.IsMember() {
		return nil, fmt.Errorf("list sessions: %q is not a member principal", principalID)
	}
	rows, err := db.QueryContext(ctx, `SELECT key FROM sessions WHERE `+principalSessionCond("context"), p.ID)
	if err != nil {
		return nil, fmt.Errorf("list %s sessions: %w", p.ID, err)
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

// PurgeResult counts what PurgePrincipalSessions deleted.
type PurgeResult struct {
	SessionKeys []string
	DeletedRows
	Surfaces int // surface_sessions rows
	DLQ      int // ingest_dlq rows
	Threads  int // threads rows (the member's synced thread list)
	Memos    int // thread_memos rows
}

// PurgePrincipalSessions deletes every session recorded for member
// principalID with all rows keyed by it (messages, and gateway.db's
// messages_fts through its triggers, summaries, Claude Code mappings,
// the session surface and dead-lettered ingress text) and the member's
// thread rows (migration 22), in one
// transaction: either all of the member's conversations are gone or none
// is. The returned keys let the caller drop them from search.db. Only
// member principals are accepted.
func PurgePrincipalSessions(ctx context.Context, db *sql.DB, principalID string) (PurgeResult, error) {
	var res PurgeResult
	p, err := principal.Parse(principalID)
	if err != nil || !p.IsMember() {
		return res, fmt.Errorf("purge: %q is not a member principal", principalID)
	}
	tables, err := DetectDependentTables(ctx, db)
	if err != nil {
		return res, err
	}
	err = database.RetryOnBusy(5, func() error {
		res = PurgeResult{}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback() //nolint:errcheck // no-op after Commit
		rows, err := tx.QueryContext(ctx, `SELECT key FROM sessions WHERE `+principalSessionCond("context"), p.ID)
		if err != nil {
			return fmt.Errorf("list sessions: %w", err)
		}
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				rows.Close()
				return err
			}
			res.SessionKeys = append(res.SessionKeys, k)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("list sessions: %w", err)
		}
		hasSurfaces, err := tableExists(ctx, tx, "surface_sessions")
		if err != nil {
			return err
		}
		hasDLQ, err := tableExists(ctx, tx, "ingest_dlq")
		if err != nil {
			return err
		}
		for _, k := range res.SessionKeys {
			d, err := DeleteSessionTx(ctx, tx, k, tables)
			if err != nil {
				return err
			}
			res.Messages += d.Messages
			res.Summaries += d.Summaries
			res.Mappings += d.Mappings
			res.Sessions += d.Sessions
			if hasSurfaces {
				r, err := tx.ExecContext(ctx, `DELETE FROM surface_sessions WHERE session_key = ?`, k)
				if err != nil {
					return fmt.Errorf("delete session surface: %w", err)
				}
				res.Surfaces += rowsAffected(r)
			}
			if hasDLQ {
				r, err := tx.ExecContext(ctx, `DELETE FROM ingest_dlq WHERE session_key = ?`, k)
				if err != nil {
					return fmt.Errorf("delete dead letters: %w", err)
				}
				res.DLQ += rowsAffected(r)
			}
		}
		// The member's synced thread list goes with the sessions it
		// points at, with its revision and settings row.
		hasThreads, err := tableExists(ctx, tx, "threads")
		if err != nil {
			return err
		}
		if hasThreads {
			r, err := tx.ExecContext(ctx, `DELETE FROM threads WHERE principal = ?`, p.ID)
			if err != nil {
				return fmt.Errorf("delete threads: %w", err)
			}
			res.Threads = rowsAffected(r)
			if _, err := tx.ExecContext(ctx, `DELETE FROM threads_meta WHERE principal = ?`, p.ID); err != nil {
				return fmt.Errorf("delete thread settings: %w", err)
			}
		}
		// Their memos of deleted threads, memo spend and due records go
		// too (migration 23). Brain copies live in the member's own
		// brain.db, removed with members/<id>/, so their queued Brain work
		// goes; queued search purges and audit lines stay (the gateway
		// finishes them; a purge of rows already gone does nothing).
		for _, table := range []string{"thread_outbox", "thread_memos", "thread_memo_spend", "thread_due"} {
			ok, err := tableExists(ctx, tx, table)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			if table == "thread_outbox" {
				// Sessions already deleted whose search rows are still
				// pending: the caller purges them with the rest.
				pending, err := pendingPurgeKeys(ctx, tx, p.ID)
				if err != nil {
					return err
				}
				res.SessionKeys = append(res.SessionKeys, pending...)
				if _, err := tx.ExecContext(ctx, `DELETE FROM thread_outbox WHERE principal = ? AND kind IN ('brain_write', 'brain_delete')`, p.ID); err != nil {
					return fmt.Errorf("delete queued brain work: %w", err)
				}
				continue
			}
			r, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE principal = ?`, p.ID)
			if err != nil {
				return fmt.Errorf("delete %s: %w", table, err)
			}
			if table == "thread_memos" {
				res.Memos = rowsAffected(r)
			}
		}
		return tx.Commit()
	})
	if err != nil {
		return PurgeResult{}, fmt.Errorf("purge %s sessions: %w", p.ID, err)
	}
	return res, nil
}

// pendingPurgeKeys returns the session keys of principalID's deleted
// sessions whose search rows are still queued for purging (thread_outbox).
func pendingPurgeKeys(ctx context.Context, tx *sql.Tx, principalID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT ref FROM thread_outbox WHERE principal = ? AND kind = 'purge'`, principalID)
	if err != nil {
		return nil, err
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

// Package shared is the household space of the multi-user design (6.1 and
// 6.3, phase 3): notes and lists that the owner and household members
// share on purpose, the owner's published household notes, and the
// state Relay keeps (mutes and each person's received messages).
//
// Everything lives under <data_dir>/members/shared/: shared.db (SQLite)
// and published.md. Nothing is created until the first write; reading an
// absent store returns nothing (the gateway does not even open it), so an
// install without members never gets the directory (NULL-1). The
// directory is inside <data_dir>/members, which the owner's file tools
// refuse (sandbox.DenyTree), so the only way any agent reads this text is
// the Shared and Relay tools, which bind every call to the caller.
//
// Audience is enforced in SQL. An item's audience is "all" or a list of
// principals; its author always belongs to it. Every read (list, get,
// search) carries the visibility condition in the same statement as the
// match, the ranking and the LIMIT, so an item outside the caller's
// audience is never read, counted or ranked. A list's entries take the
// list's audience. An id the caller cannot see is reported exactly like
// an id that does not exist (ErrNotFound), and ids are 96 random bits, so
// the store answers no question about items outside the caller's
// audience. Changes need the author or the owner (a list's author also
// for its entries; anyone in the audience may add, tick or untick
// entries); only the author changes the audience.
//
// The package is stdlib plus database/sql: the gateway registers the
// SQLite driver (modernc.org/sqlite) like every other store.
package shared

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"conduit/internal/principal"
)

// Names under the members directory.
const (
	DirName       = "shared"
	DBFile        = "shared.db"
	PublishedFile = "published.md"
)

// Item kinds.
const (
	KindNote     = "note"
	KindList     = "list"
	KindListItem = "list_item"
)

// AudienceAll is the audience of an item every household person can see.
const AudienceAll = "all"

// Bounds that do not depend on who writes.
const (
	MaxTitleRunes   = 200
	MaxAudience     = 16
	MaxListEntries  = 200
	MaxListResults  = 100
	MaxSearchResult = 50
	previewRunes    = 240
)

// Errors (errors.Is-comparable). Their text is shown to the model and to
// clients, so none names an item, a person or a path.
var (
	ErrNotFound     = errors.New("no such shared item")
	ErrNotAllowed   = errors.New("only the item's author or the owner can change or delete it")
	ErrAudienceOnly = errors.New("only the item's author can change who it is shared with")
	ErrAudience     = errors.New("audience must be \"all\" or a list of household people (the owner or members)")
	ErrKind         = errors.New("kind must be note or list")
	ErrNotList      = errors.New("that item is not a list")
	ErrNotEntry     = errors.New("that item is not a list entry")
	ErrEmpty        = errors.New("a shared item needs a title or text")
	ErrText         = errors.New("text must be valid UTF-8 without NUL characters")
	ErrTitleLong    = fmt.Errorf("a title is at most %d characters", MaxTitleRunes)
	ErrItemTooLarge = errors.New("the item is larger than your limit for one shared item")
	ErrTooManyItems = errors.New("you have as many shared items as your limit allows; delete one first")
	ErrAuthorFull   = errors.New("your shared items use all the space your limit allows; delete some first")
	ErrStoreFull    = errors.New("the household space is full; delete some of your own items (or ask the owner to make room)")
	ErrListFull     = fmt.Errorf("a list has at most %d entries", MaxListEntries)
	ErrNotDirectory = errors.New("the household space is not a plain directory")
)

// Caps bound what one principal writes. Zero fields are refused writes.
type Caps struct {
	MaxItems     int
	MaxItemBytes int
	MaxBytes     int64
	// MaxStoreBytes bounds the whole space, whoever wrote it.
	MaxStoreBytes int64
}

// Item is one shared note, list or list entry.
type Item struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	ListID    string    `json:"list_id,omitempty"`
	Title     string    `json:"title,omitempty"`
	Body      string    `json:"body,omitempty"`
	Checked   bool      `json:"checked,omitempty"`
	Pinned    bool      `json:"pinned,omitempty"`
	Author    string    `json:"author"`
	UpdatedBy string    `json:"updated_by,omitempty"`
	Audience  []string  `json:"audience,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// Entries are a list's entries (Get only), oldest first.
	Entries []Item `json:"entries,omitempty"`
	// EntryCount is a list's number of entries (List and Search).
	EntryCount int `json:"entry_count,omitempty"`
	// Truncated marks a Body cut to a preview (List).
	Truncated bool `json:"truncated,omitempty"`
}

// Store is an open shared.db. All methods are safe for concurrent use.
type Store struct {
	db  *sql.DB
	dir string
	// mu serializes writes, so a cap check and the write it guards see the
	// same totals (the database's immediate transactions do the same
	// across processes).
	mu sync.Mutex
}

// Dir returns the household directory under the members directory.
func Dir(membersDir string) string { return filepath.Join(membersDir, DirName) }

// Exists reports whether a shared.db is present in dir (a regular file).
func Exists(dir string) bool {
	info, err := os.Lstat(filepath.Join(dir, DBFile))
	return err == nil && info.Mode().IsRegular()
}

// checkDir reports whether path is absent or a real directory; a symlink
// or a file is refused, so a link planted on the host cannot move the
// household space.
func checkDir(path string) (exists bool, err error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
		return false, ErrNotDirectory
	}
	return true, nil
}

// ensureDir creates dir (0700) under its parent when absent, refusing
// symlinks on the way.
func ensureDir(dir string) error {
	for _, d := range []string{filepath.Dir(dir), dir} {
		ok, err := checkDir(d)
		if err != nil {
			return err
		}
		if ok {
			continue
		}
		if err := os.Mkdir(d, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		if _, err := checkDir(d); err != nil {
			return err
		}
	}
	return nil
}

// Open opens (creating it when absent) the store in dir, the household
// directory, with dsn turning a file path into the driver's DSN.
func Open(dir string, dsn func(path string) string) (*Store, error) {
	if err := ensureDir(dir); err != nil {
		return nil, fmt.Errorf("household space: %w", err)
	}
	path := filepath.Join(dir, DBFile)
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("household space: %s is not a regular file", DBFile)
	}
	// secure_delete: deleted rows (a purge, a deleted note) are
	// overwritten in the file, not left in free pages (review L5).
	db, err := sql.Open("sqlite", dsn(path)+"&"+url.Values{"_pragma": []string{"secure_delete=ON"}}.Encode())
	if err != nil {
		return nil, fmt.Errorf("open household space: %w", err)
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(0)
	if err := migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	_ = os.Chmod(path, 0o600)
	return &Store{db: db, dir: dir}, nil
}

// Close closes the database.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// schemaVersion is PRAGMA user_version after migrate.
const schemaVersion = 1

const schemaV1 = `
CREATE TABLE IF NOT EXISTS items (
	seq          INTEGER PRIMARY KEY,
	id           TEXT NOT NULL UNIQUE,
	kind         TEXT NOT NULL CHECK (kind IN ('note', 'list', 'list_item')),
	parent_id    TEXT,
	title        TEXT NOT NULL DEFAULT '',
	body         TEXT NOT NULL DEFAULT '',
	checked      INTEGER NOT NULL DEFAULT 0,
	pinned       INTEGER NOT NULL DEFAULT 0,
	author       TEXT NOT NULL,
	updated_by   TEXT NOT NULL,
	audience_all INTEGER NOT NULL DEFAULT 0,
	bytes        INTEGER NOT NULL,
	created_at   TEXT NOT NULL,
	updated_at   TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS items_parent ON items(parent_id);
CREATE INDEX IF NOT EXISTS items_author ON items(author);
CREATE TABLE IF NOT EXISTS audience (
	item_id   TEXT NOT NULL,
	principal TEXT NOT NULL,
	PRIMARY KEY (item_id, principal)
);
CREATE INDEX IF NOT EXISTS audience_principal ON audience(principal);
CREATE VIRTUAL TABLE IF NOT EXISTS items_fts USING fts5(title, body, content='items', content_rowid='seq', tokenize='porter unicode61');
CREATE TRIGGER IF NOT EXISTS items_fts_ai AFTER INSERT ON items BEGIN
	INSERT INTO items_fts(rowid, title, body) VALUES (new.seq, new.title, new.body);
END;
CREATE TRIGGER IF NOT EXISTS items_fts_ad AFTER DELETE ON items BEGIN
	INSERT INTO items_fts(items_fts, rowid, title, body) VALUES ('delete', old.seq, old.title, old.body);
END;
CREATE TRIGGER IF NOT EXISTS items_fts_au AFTER UPDATE OF title, body ON items BEGIN
	INSERT INTO items_fts(items_fts, rowid, title, body) VALUES ('delete', old.seq, old.title, old.body);
	INSERT INTO items_fts(rowid, title, body) VALUES (new.seq, new.title, new.body);
END;
CREATE TABLE IF NOT EXISTS relay_mutes (
	recipient  TEXT NOT NULL,
	sender     TEXT NOT NULL,
	created_at TEXT NOT NULL,
	PRIMARY KEY (recipient, sender)
);
CREATE TABLE IF NOT EXISTS relay_inbox (
	seq        INTEGER PRIMARY KEY,
	recipient  TEXT NOT NULL,
	sender     TEXT NOT NULL,
	text       TEXT NOT NULL,
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS relay_inbox_recipient ON relay_inbox(recipient, seq);
CREATE TABLE IF NOT EXISTS relay_rate (
	sender TEXT NOT NULL,
	at     TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS relay_rate_sender ON relay_rate(sender, at);
`

func migrate(db *sql.DB) error {
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return fmt.Errorf("household space: read schema version: %w", err)
	}
	if v > schemaVersion {
		return fmt.Errorf("household space: schema version %d is newer than this build (%d)", v, schemaVersion)
	}
	// The schema is idempotent (IF NOT EXISTS), so it is applied on every
	// open: a store created before a table was added gets it.
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // after Commit it is a no-op
	if _, err := tx.Exec(schemaV1); err != nil {
		return fmt.Errorf("household space: create schema: %w", err)
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// FTS5 secure-delete (SQLite 3.42+): deleted rows' tokens are removed
	// from the index pages too. An older SQLite ignores nothing: the call
	// fails and the index keeps the default (documented).
	_, _ = db.Exec(`INSERT INTO items_fts(items_fts, rank) VALUES ('secure-delete', 1)`)
	return nil
}

// newID returns a fresh item id: "sh_" and 96 random bits.
func newID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "sh_" + hex.EncodeToString(b[:]), nil
}

// timeLayout has a fixed width (UTC, nine fraction digits), so stored
// times compare correctly as text in ORDER BY and range conditions.
const timeLayout = "2006-01-02T15:04:05.000000000Z"

func fmtTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(s string) time.Time {
	t, err := time.Parse(timeLayout, s)
	if err != nil {
		t, _ = time.Parse(time.RFC3339Nano, s)
	}
	return t.UTC()
}

// CleanText checks text (valid UTF-8, no NUL) and removes the other
// control characters except newline and tab (carriage returns go too),
// the line and paragraph separators, and every Cf format character
// (zero-width characters, bidi overrides and isolates, BOM, soft hyphen),
// so text cannot hide or reorder what a confirmation prompt, a notice or
// a reader shows.
func CleanText(s string) (string, error) {
	if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
		return "", ErrText
	}
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return -1
		}
		return r
	}, s), nil
}

// cleanTitle is CleanText on one line, bounded.
func cleanTitle(s string) (string, error) {
	s, err := CleanText(s)
	if err != nil {
		return "", err
	}
	s = strings.TrimSpace(strings.Join(strings.Fields(s), " "))
	if utf8.RuneCountInString(s) > MaxTitleRunes {
		return "", ErrTitleLong
	}
	return s, nil
}

// NormalizeAudience turns an audience as given into the stored form: nil
// for "all", else the distinct principals other than the author (who is
// always in the audience), each the owner or a well-formed member. all
// reports the "all" audience. It checks only form; who exists is the
// gateway's check.
func NormalizeAudience(author string, in []string) (list []string, all bool, err error) {
	if len(in) == 0 {
		return nil, true, nil
	}
	seen := map[string]bool{}
	for _, raw := range in {
		id := strings.TrimSpace(raw)
		if strings.EqualFold(id, AudienceAll) {
			return nil, true, nil
		}
		p, perr := principal.Parse(id)
		if perr != nil || !(p.IsOwner() || p.IsMember()) {
			return nil, false, ErrAudience
		}
		if p.ID == author || seen[p.ID] {
			continue
		}
		seen[p.ID] = true
		list = append(list, p.ID)
	}
	if len(list) > MaxAudience {
		return nil, false, fmt.Errorf("%w (at most %d)", ErrAudience, MaxAudience)
	}
	return list, false, nil
}

// visibleSQL is the visibility condition for the top-level item alias t
// and the caller's principal ID bound twice: the item is for everyone,
// the caller wrote it, or the caller is in its audience.
const visibleSQL = `(t.audience_all = 1 OR t.author = ? OR EXISTS (SELECT 1 FROM audience a WHERE a.item_id = t.id AND a.principal = ?))`

// itemColumns selects an item row i (with its top-level item t).
const itemColumns = `i.id, i.kind, COALESCE(i.parent_id, ''), i.title, i.body, i.checked, i.pinned, i.author, i.updated_by, i.created_at, i.updated_at`

type scanner interface{ Scan(dest ...any) error }

func scanItem(r scanner) (Item, error) {
	var it Item
	var checked, pinned int
	var created, updated string
	if err := r.Scan(&it.ID, &it.Kind, &it.ListID, &it.Title, &it.Body, &checked, &pinned, &it.Author,
		&it.UpdatedBy, &created, &updated); err != nil {
		return Item{}, err
	}
	it.Checked, it.Pinned = checked != 0, pinned != 0
	it.CreatedAt, it.UpdatedAt = parseTime(created), parseTime(updated)
	if it.UpdatedBy == it.Author {
		it.UpdatedBy = ""
	}
	return it, nil
}

// audienceOf returns the stored audience of top-level item id.
func audienceOf(ctx context.Context, q querier, id string, all bool) ([]string, error) {
	if all {
		return []string{AudienceAll}, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT principal FROM audience WHERE item_id = ? ORDER BY principal`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

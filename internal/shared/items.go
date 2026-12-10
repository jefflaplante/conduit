package shared

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"conduit/internal/ftsquery"
	"conduit/internal/principal"
)

// NewItem is what Create writes.
type NewItem struct {
	Kind     string
	Title    string
	Body     string
	Audience []string // nil or ["all"] = everyone
	Pinned   bool
}

// Update changes an item; nil fields stay as they are.
type Update struct {
	Title    *string
	Body     *string
	Audience *[]string
	Pinned   *bool
}

// found is an item row with what the permission checks need of its
// top-level item.
type found struct {
	item        Item
	topID       string
	topAuthor   string
	topKind     string
	audienceAll bool
}

// lookup returns item id when caller may see it, else ErrNotFound (for a
// missing id and an invisible one alike).
func lookup(ctx context.Context, q querier, caller principal.Principal, id string) (found, error) {
	row := q.QueryRowContext(ctx, `SELECT `+itemColumns+`, t.id, t.author, t.kind, t.audience_all
		FROM items i JOIN items t ON t.id = COALESCE(i.parent_id, i.id)
		WHERE i.id = ? AND `+visibleSQL, id, caller.ID, caller.ID)
	var f found
	var all int
	var checked, pinned int
	var created, updated string
	it := &f.item
	err := row.Scan(&it.ID, &it.Kind, &it.ListID, &it.Title, &it.Body, &checked, &pinned, &it.Author,
		&it.UpdatedBy, &created, &updated, &f.topID, &f.topAuthor, &f.topKind, &all)
	if errors.Is(err, sql.ErrNoRows) {
		return found{}, ErrNotFound
	}
	if err != nil {
		return found{}, err
	}
	it.Checked, it.Pinned = checked != 0, pinned != 0
	it.CreatedAt, it.UpdatedAt = parseTime(created), parseTime(updated)
	if it.UpdatedBy == it.Author {
		it.UpdatedBy = ""
	}
	f.audienceAll = all != 0
	return f, nil
}

// mayChange reports whether caller may edit or delete f: its author, the
// owner, or, for a list entry, the list's author.
func (f found) mayChange(caller principal.Principal) bool {
	return caller.IsOwner() || f.item.Author == caller.ID || (f.item.Kind == KindListItem && f.topAuthor == caller.ID)
}

// checkCaps refuses a write that would take caller past caps: an item of
// itemBytes, adding items rows and growth bytes in total. A write that
// does not grow is never refused for size.
func checkCaps(ctx context.Context, tx *sql.Tx, caller principal.Principal, caps Caps, items, itemBytes int, growth int64) error {
	if itemBytes > caps.MaxItemBytes {
		return ErrItemTooLarge
	}
	var count int
	var mine, total int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(bytes), 0) FROM items WHERE author = ?`, caller.ID).Scan(&count, &mine); err != nil {
		return err
	}
	if items > 0 && count+items > caps.MaxItems {
		return ErrTooManyItems
	}
	if growth <= 0 {
		return nil
	}
	if mine+growth > caps.MaxBytes {
		return ErrAuthorFull
	}
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(bytes), 0) FROM items`).Scan(&total); err != nil {
		return err
	}
	if total+growth > caps.MaxStoreBytes {
		return ErrStoreFull
	}
	return nil
}

func (s *Store) begin(ctx context.Context) (*sql.Tx, func(), error) {
	s.mu.Lock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		s.mu.Unlock()
		return nil, nil, err
	}
	return tx, func() { _ = tx.Rollback(); s.mu.Unlock() }, nil
}

// Create writes a new note or list authored by caller.
func (s *Store) Create(ctx context.Context, caller principal.Principal, in NewItem, caps Caps, now time.Time) (Item, error) {
	if in.Kind != KindNote && in.Kind != KindList {
		return Item{}, ErrKind
	}
	title, err := cleanTitle(in.Title)
	if err != nil {
		return Item{}, err
	}
	body, err := CleanText(in.Body)
	if err != nil {
		return Item{}, err
	}
	if title == "" && body == "" {
		return Item{}, ErrEmpty
	}
	aud, all, err := NormalizeAudience(caller.ID, in.Audience)
	if err != nil {
		return Item{}, err
	}
	id, err := newID()
	if err != nil {
		return Item{}, err
	}
	size := len(title) + len(body)
	tx, done, err := s.begin(ctx)
	if err != nil {
		return Item{}, err
	}
	defer done()
	if err := checkCaps(ctx, tx, caller, caps, 1, size, int64(size)); err != nil {
		return Item{}, err
	}
	ts := fmtTime(now)
	if _, err := tx.ExecContext(ctx, `INSERT INTO items (id, kind, title, body, pinned, author, updated_by, audience_all, bytes, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, id, in.Kind, title, body, boolInt(in.Pinned), caller.ID, caller.ID,
		boolInt(all), size, ts, ts); err != nil {
		return Item{}, fmt.Errorf("create shared item: %w", err)
	}
	if err := setAudience(ctx, tx, id, aud); err != nil {
		return Item{}, err
	}
	if err := tx.Commit(); err != nil {
		return Item{}, err
	}
	return s.Get(ctx, caller, id)
}

func setAudience(ctx context.Context, tx *sql.Tx, id string, aud []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM audience WHERE item_id = ?`, id); err != nil {
		return err
	}
	for _, p := range aud {
		if _, err := tx.ExecContext(ctx, `INSERT INTO audience (item_id, principal) VALUES (?, ?)`, id, p); err != nil {
			return err
		}
	}
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Get returns item id with, for a list, its entries; ErrNotFound when the
// caller cannot see it.
func (s *Store) Get(ctx context.Context, caller principal.Principal, id string) (Item, error) {
	f, err := lookup(ctx, s.db, caller, id)
	if err != nil {
		return Item{}, err
	}
	it := f.item
	if it.Kind == KindListItem {
		return it, nil
	}
	if it.Audience, err = audienceOf(ctx, s.db, it.ID, f.audienceAll); err != nil {
		return Item{}, err
	}
	if it.Kind == KindList {
		rows, err := s.db.QueryContext(ctx, `SELECT `+itemColumns+` FROM items i WHERE i.parent_id = ? ORDER BY i.seq`, it.ID)
		if err != nil {
			return Item{}, err
		}
		defer rows.Close()
		for rows.Next() {
			e, err := scanItem(rows)
			if err != nil {
				return Item{}, err
			}
			it.Entries = append(it.Entries, e)
		}
		if err := rows.Err(); err != nil {
			return Item{}, err
		}
		it.EntryCount = len(it.Entries)
	}
	return it, nil
}

// List returns the notes and lists caller can see (kind "" = both),
// pinned first, then most recently changed; bodies are previews.
func (s *Store) List(ctx context.Context, caller principal.Principal, kind string, limit int) ([]Item, error) {
	if kind != "" && kind != KindNote && kind != KindList {
		return nil, ErrKind
	}
	if limit <= 0 || limit > MaxListResults {
		limit = MaxListResults
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+itemColumns+`, t.audience_all,
			(SELECT COUNT(*) FROM items e WHERE e.parent_id = i.id)
		FROM items i JOIN items t ON t.id = i.id
		WHERE i.parent_id IS NULL AND (? = '' OR i.kind = ?) AND `+visibleSQL+`
		ORDER BY i.pinned DESC, i.updated_at DESC, i.seq DESC
		LIMIT ?`, kind, kind, caller.ID, caller.ID, limit)
	if err != nil {
		return nil, err
	}
	out, alls, err := scanTop(rows)
	if err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Audience, err = audienceOf(ctx, s.db, out[i].ID, alls[i]); err != nil {
			return nil, err
		}
		out[i].Body, out[i].Truncated = preview(out[i].Body)
	}
	return out, nil
}

func scanTop(rows *sql.Rows) ([]Item, []bool, error) {
	defer rows.Close()
	var out []Item
	var alls []bool
	for rows.Next() {
		var it Item
		var checked, pinned, all int
		var created, updated string
		if err := rows.Scan(&it.ID, &it.Kind, &it.ListID, &it.Title, &it.Body, &checked, &pinned, &it.Author,
			&it.UpdatedBy, &created, &updated, &all, &it.EntryCount); err != nil {
			return nil, nil, err
		}
		it.Checked, it.Pinned = checked != 0, pinned != 0
		it.CreatedAt, it.UpdatedAt = parseTime(created), parseTime(updated)
		if it.UpdatedBy == it.Author {
			it.UpdatedBy = ""
		}
		out = append(out, it)
		alls = append(alls, all != 0)
	}
	return out, alls, rows.Err()
}

func preview(s string) (string, bool) {
	if utf8.RuneCountInString(s) <= previewRunes {
		return s, false
	}
	return string([]rune(s)[:previewRunes]) + "…", true
}

// Search returns the items caller can see whose title or text matches
// query, best match first. The visibility condition is in the statement
// that matches, ranks and limits, so other people's items are never
// ranked or counted. A matching list entry is returned as itself, with
// its list's id.
func (s *Store) Search(ctx context.Context, caller principal.Principal, query string, limit int) ([]Item, error) {
	fq := ftsquery.Build(query)
	if fq == "" {
		return nil, nil
	}
	if limit <= 0 || limit > MaxSearchResult {
		limit = MaxSearchResult
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+itemColumns+`, t.audience_all,
			(SELECT COUNT(*) FROM items e WHERE e.parent_id = i.id)
		FROM items_fts f
		JOIN items i ON i.seq = f.rowid
		JOIN items t ON t.id = COALESCE(i.parent_id, i.id)
		WHERE items_fts MATCH ? AND `+visibleSQL+`
		ORDER BY f.rank
		LIMIT ?`, fq, caller.ID, caller.ID, limit)
	if err != nil {
		return nil, fmt.Errorf("search shared items: %w", err)
	}
	out, alls, err := scanTop(rows)
	if err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Kind != KindListItem {
			if out[i].Audience, err = audienceOf(ctx, s.db, out[i].ID, alls[i]); err != nil {
				return nil, err
			}
		}
		out[i].Body, out[i].Truncated = preview(out[i].Body)
	}
	return out, nil
}

// Update changes item id for caller (see the package rules).
func (s *Store) Update(ctx context.Context, caller principal.Principal, id string, u Update, caps Caps, now time.Time) (Item, error) {
	tx, done, err := s.begin(ctx)
	if err != nil {
		return Item{}, err
	}
	defer done()
	f, err := lookup(ctx, tx, caller, id)
	if err != nil {
		return Item{}, err
	}
	if !f.mayChange(caller) {
		return Item{}, ErrNotAllowed
	}
	if u.Audience != nil && (f.item.Kind == KindListItem || f.item.Author != caller.ID) {
		return Item{}, ErrAudienceOnly
	}
	title, body := f.item.Title, f.item.Body
	if u.Title != nil {
		if title, err = cleanTitle(*u.Title); err != nil {
			return Item{}, err
		}
	}
	if u.Body != nil {
		if f.item.Kind == KindListItem {
			return Item{}, errors.New("a list entry has only a title")
		}
		if body, err = CleanText(*u.Body); err != nil {
			return Item{}, err
		}
	}
	if title == "" && body == "" {
		return Item{}, ErrEmpty
	}
	old := len(f.item.Title) + len(f.item.Body)
	size := len(title) + len(body)
	growth := int64(size - old)
	if f.item.Author != caller.ID {
		// The owner editing someone else's item: the item stays its
		// author's; only the item and store bounds apply.
		capsOther := caps
		capsOther.MaxBytes = 1 << 62
		if err := checkCaps(ctx, tx, caller, capsOther, 0, size, growth); err != nil {
			return Item{}, err
		}
	} else if err := checkCaps(ctx, tx, caller, caps, 0, size, growth); err != nil {
		return Item{}, err
	}
	pinned := f.item.Pinned
	if u.Pinned != nil {
		pinned = *u.Pinned
	}
	if _, err := tx.ExecContext(ctx, `UPDATE items SET title = ?, body = ?, pinned = ?, bytes = ?, updated_by = ?, updated_at = ? WHERE id = ?`,
		title, body, boolInt(pinned), size, caller.ID, fmtTime(now), id); err != nil {
		return Item{}, err
	}
	if u.Audience != nil {
		aud, all, err := NormalizeAudience(caller.ID, *u.Audience)
		if err != nil {
			return Item{}, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE items SET audience_all = ? WHERE id = ?`, boolInt(all), id); err != nil {
			return Item{}, err
		}
		if err := setAudience(ctx, tx, id, aud); err != nil {
			return Item{}, err
		}
		// Someone taken off a list's audience loses their entries on it
		// (they could no longer see or delete them): entries stay only for
		// the list's author and the people still in the audience.
		if f.item.Kind == KindList && !all {
			if _, err := tx.ExecContext(ctx, `DELETE FROM items WHERE parent_id = ? AND author != ?
				AND author NOT IN (SELECT principal FROM audience WHERE item_id = ?)`, id, f.item.Author, id); err != nil {
				return Item{}, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return Item{}, err
	}
	return s.Get(ctx, caller, id)
}

// AppendItem adds an entry to list listID; anyone who can see the list
// may. It returns the list.
func (s *Store) AppendItem(ctx context.Context, caller principal.Principal, listID, text string, caps Caps, now time.Time) (Item, error) {
	title, err := cleanTitle(text)
	if err != nil {
		return Item{}, err
	}
	if title == "" {
		return Item{}, ErrEmpty
	}
	id, err := newID()
	if err != nil {
		return Item{}, err
	}
	tx, done, err := s.begin(ctx)
	if err != nil {
		return Item{}, err
	}
	defer done()
	f, err := lookup(ctx, tx, caller, listID)
	if err != nil {
		return Item{}, err
	}
	if f.item.Kind != KindList {
		return Item{}, ErrNotList
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM items WHERE parent_id = ?`, listID).Scan(&n); err != nil {
		return Item{}, err
	}
	if n >= MaxListEntries {
		return Item{}, ErrListFull
	}
	if err := checkCaps(ctx, tx, caller, caps, 1, len(title), int64(len(title))); err != nil {
		return Item{}, err
	}
	ts := fmtTime(now)
	if _, err := tx.ExecContext(ctx, `INSERT INTO items (id, kind, parent_id, title, author, updated_by, bytes, created_at, updated_at)
		VALUES (?, 'list_item', ?, ?, ?, ?, ?, ?, ?)`, id, listID, title, caller.ID, caller.ID, len(title), ts, ts); err != nil {
		return Item{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE items SET updated_at = ?, updated_by = ? WHERE id = ?`, ts, caller.ID, listID); err != nil {
		return Item{}, err
	}
	if err := tx.Commit(); err != nil {
		return Item{}, err
	}
	return s.Get(ctx, caller, listID)
}

// CheckItem ticks (or unticks) list entry id; anyone who can see the list
// may. It returns the list.
func (s *Store) CheckItem(ctx context.Context, caller principal.Principal, id string, checked bool, now time.Time) (Item, error) {
	tx, done, err := s.begin(ctx)
	if err != nil {
		return Item{}, err
	}
	defer done()
	f, err := lookup(ctx, tx, caller, id)
	if err != nil {
		return Item{}, err
	}
	if f.item.Kind != KindListItem {
		return Item{}, ErrNotEntry
	}
	ts := fmtTime(now)
	if _, err := tx.ExecContext(ctx, `UPDATE items SET checked = ?, updated_by = ?, updated_at = ? WHERE id = ?`,
		boolInt(checked), caller.ID, ts, id); err != nil {
		return Item{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE items SET updated_at = ?, updated_by = ? WHERE id = ?`, ts, caller.ID, f.topID); err != nil {
		return Item{}, err
	}
	if err := tx.Commit(); err != nil {
		return Item{}, err
	}
	return s.Get(ctx, caller, f.topID)
}

// Deleted describes a removed item for the audit and change notices.
type Deleted struct {
	ID     string
	Kind   string
	ListID string
	// Author is the author of the top-level item (the list, for an entry).
	Author string
	// Audience of the top-level item before the delete (for notices).
	Audience []string
}

// Delete removes item id (a list with its entries). ErrNotFound when the
// caller cannot see it, ErrNotAllowed when they may not change it.
func (s *Store) Delete(ctx context.Context, caller principal.Principal, id string, now time.Time) (Deleted, error) {
	tx, done, err := s.begin(ctx)
	if err != nil {
		return Deleted{}, err
	}
	defer done()
	f, err := lookup(ctx, tx, caller, id)
	if err != nil {
		return Deleted{}, err
	}
	if !f.mayChange(caller) {
		return Deleted{}, ErrNotAllowed
	}
	aud, err := audienceOf(ctx, tx, f.topID, f.audienceAll)
	if err != nil {
		return Deleted{}, err
	}
	d := Deleted{ID: id, Kind: f.item.Kind, ListID: f.item.ListID, Author: f.topAuthor, Audience: aud}
	if f.item.Kind != KindListItem {
		if _, err := tx.ExecContext(ctx, `DELETE FROM items WHERE parent_id = ?`, id); err != nil {
			return Deleted{}, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM audience WHERE item_id = ?`, id); err != nil {
			return Deleted{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM items WHERE id = ?`, id); err != nil {
		return Deleted{}, err
	}
	if f.item.Kind == KindListItem {
		if _, err := tx.ExecContext(ctx, `UPDATE items SET updated_at = ?, updated_by = ? WHERE id = ?`,
			fmtTime(now), caller.ID, f.topID); err != nil {
			return Deleted{}, err
		}
	}
	return d, tx.Commit()
}

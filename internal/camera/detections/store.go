// Package detections keeps what the cameras recognized: a row per event of
// the console's feed in gateway.db (migration 35), a still taken shortly
// after each began, and the periods in which the gateway was listening, so
// a quiet hour can be told from one it did not see. Standard library only;
// it talks to no camera.
package detections

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Kinds are the kinds of detection, by how much they matter when an event
// names several. Their order is the bit order of the kinds column.
var Kinds = []string{"person", "vehicle", "animal", "package"}

// KindOf is the kind one of the console's types stands for, "" for none.
func KindOf(t string) string {
	switch t {
	case "face":
		return "person"
	case "licensePlate":
		return "vehicle"
	}
	if slices.Contains(Kinds, t) {
		return t
	}
	return ""
}

func maskOf(kinds []string) int {
	m := 0
	for _, k := range kinds {
		if i := slices.Index(Kinds, KindOf(k)); i >= 0 {
			m |= 1 << i
		}
	}
	return m
}

func kindsOf(mask int) []string {
	var out []string
	for i, k := range Kinds {
		if mask&(1<<i) != 0 {
			out = append(out, k)
		}
	}
	return out
}

// Detection is one event as clients see it. Times are Unix milliseconds.
type Detection struct {
	ID     int64  `json:"id"`
	Camera string `json:"camera"`
	// Kind is the most important of Kinds.
	Kind  string   `json:"kind"`
	Kinds []string `json:"kinds"`
	Start int64    `json:"start"`
	// End is 0 while it lasts.
	End int64 `json:"end,omitempty"`
	// EndUnknown: the gateway stopped hearing of it before it ended, End
	// is the last it knows.
	EndUnknown bool `json:"end_unknown,omitempty"`
	// Still: there is a picture of it.
	Still bool `json:"still,omitempty"`
}

// Span is a period in which the gateway was listening.
type Span struct {
	From int64 `json:"from"`
	To   int64 `json:"to"`
}

// Event is one message of the feed. An update may carry only what changed.
type Event struct {
	ID     string
	Camera string
	Kinds  []string // the console's types
	Start  int64
	End    int64
}

// ErrNotFound: no detection has this id.
var ErrNotFound = errors.New("no such detection")

// Store reads and writes the two tables.
type Store struct{ db *sql.DB }

// NewStore wraps gateway.db (migration 35 applied).
func NewStore(db *sql.DB) *Store { return &Store{db: db} }

const columns = `id, camera, kinds, started_at, ended_at, end_known, still_bytes`

type scanner interface{ Scan(...any) error }

func scan(r scanner) (Detection, error) {
	var d Detection
	var mask, known int
	var still int64
	if err := r.Scan(&d.ID, &d.Camera, &mask, &d.Start, &d.End, &known, &still); err != nil {
		return d, err
	}
	d.Kinds = kindsOf(mask)
	if len(d.Kinds) > 0 {
		d.Kind = d.Kinds[0]
	}
	d.EndUnknown = d.End > 0 && known == 0
	d.Still = still != 0
	return d, nil
}

// Put records an event or what an update says is new about it. ok is false
// when there is nothing to record: an update of an event never recorded
// that does not name its camera and a kind. added says the row is new, and
// changed that it differs from before.
func (s *Store) Put(ctx context.Context, e Event, now int64) (d Detection, added, changed bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return d, false, false, err
	}
	defer tx.Rollback()
	mask := maskOf(e.Kinds)
	old, err := scan(tx.QueryRowContext(ctx, `SELECT `+columns+` FROM camera_detections WHERE event_id = ?`, e.ID))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if e.Camera == "" || mask == 0 {
			return d, false, false, nil
		}
		start := e.Start
		if start <= 0 || start > now {
			start = now
		}
		end, known := endOf(e.End, start, now)
		d, err = scan(tx.QueryRowContext(ctx, `INSERT INTO camera_detections (event_id, camera, kinds, started_at, ended_at, end_known, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?) RETURNING `+columns, e.ID, e.Camera, mask, start, end, known, now))
		added = true
	case err != nil:
		return d, false, false, err
	default:
		start, end, known := old.Start, old.End, 0
		if old.End > 0 && !old.EndUnknown {
			known = 1
		}
		if e.Start > 0 && e.Start <= now {
			start = e.Start
		}
		if e.End > 0 {
			end, known = endOf(e.End, start, now)
		} else if old.EndUnknown {
			end = 0 // it goes on after all
		}
		d, err = scan(tx.QueryRowContext(ctx, `UPDATE camera_detections SET kinds = kinds | ?, started_at = ?, ended_at = ?, end_known = ?, updated_at = ?
			WHERE id = ? RETURNING `+columns, mask, start, end, known, now, old.ID))
	}
	if err != nil {
		return d, false, false, err
	}
	if err := tx.Commit(); err != nil {
		return d, false, false, err
	}
	return d, added, added || !same(old, d), nil
}

func endOf(end, start, now int64) (int64, int) {
	if end <= 0 {
		return 0, 0
	}
	return max(min(end, now), start), 1
}

func same(a, b Detection) bool {
	return a.ID == b.ID && a.Start == b.Start && a.End == b.End && a.EndUnknown == b.EndUnknown && a.Still == b.Still && slices.Equal(a.Kinds, b.Kinds)
}

// CloseOpen ends the events under way that were last heard of before
// heard, at the time of that news or at, whichever is later: nobody will
// say how they ended.
func (s *Store) CloseOpen(ctx context.Context, heard, at int64) ([]Detection, error) {
	rows, err := s.db.QueryContext(ctx, `UPDATE camera_detections SET ended_at = max(started_at, updated_at, ?), end_known = 0
		WHERE ended_at = 0 AND updated_at < ? RETURNING `+columns, at, heard)
	return collect(rows, err)
}

func collect(rows *sql.Rows, err error) ([]Detection, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Detection{}
	for rows.Next() {
		d, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Query is what List looks for. Zero fields do not narrow it.
type Query struct {
	Cameras []string
	Kinds   []string
	// From and To bound the time: detections that touch [From, To).
	From, To int64
	// Before is a Next from an earlier page.
	Before string
	Limit  int
}

// Page is one page of detections, the latest first.
type Page struct {
	Detections []Detection `json:"detections"`
	// Next asks for the older ones, "" when there are none.
	Next string `json:"next,omitempty"`
}

// Limits of a page.
const (
	DefaultLimit = 200
	MaxLimit     = 1000
)

// ErrCursor: Before is not one of this package's cursors.
var ErrCursor = errors.New("not a page of detections")

// List returns a page of detections.
func (s *Store) List(ctx context.Context, q Query) (Page, error) {
	where, args := []string{"1 = 1"}, []any{}
	add := func(cond string, v ...any) { where, args = append(where, cond), append(args, v...) }
	if q.To > 0 {
		add("started_at < ?", q.To)
	}
	if q.From > 0 {
		add("(started_at >= ? OR ended_at = 0 OR ended_at > ?)", q.From, q.From)
	}
	if len(q.Cameras) > 0 {
		marks := strings.TrimSuffix(strings.Repeat("?,", len(q.Cameras)), ",")
		where = append(where, "camera IN ("+marks+")")
		for _, c := range q.Cameras {
			args = append(args, c)
		}
	}
	if len(q.Kinds) > 0 {
		add("kinds & ? <> 0", maskOf(q.Kinds))
	}
	if q.Before != "" {
		at, id, ok := parseCursor(q.Before)
		if !ok {
			return Page{}, ErrCursor
		}
		add("(started_at, id) < (?, ?)", at, id)
	}
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	limit = min(limit, MaxLimit)
	rows, err := s.db.QueryContext(ctx, `SELECT `+columns+` FROM camera_detections WHERE `+strings.Join(where, " AND ")+
		` ORDER BY started_at DESC, id DESC LIMIT `+strconv.Itoa(limit+1), args...)
	list, err := collect(rows, err)
	if err != nil {
		return Page{}, err
	}
	p := Page{Detections: list}
	if len(list) > limit {
		p.Detections = list[:limit]
		last := list[limit-1]
		p.Next = fmt.Sprintf("%d.%d", last.Start, last.ID)
	}
	return p, nil
}

func parseCursor(s string) (at, id int64, ok bool) {
	a, b, found := strings.Cut(s, ".")
	at, err1 := strconv.ParseInt(a, 10, 64)
	id, err2 := strconv.ParseInt(b, 10, 64)
	return at, id, found && err1 == nil && err2 == nil
}

// Get returns one detection.
func (s *Store) Get(ctx context.Context, id int64) (Detection, error) {
	d, err := scan(s.db.QueryRowContext(ctx, `SELECT `+columns+` FROM camera_detections WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrNotFound
	}
	return d, err
}

// Latest returns each camera's last detection.
func (s *Store) Latest(ctx context.Context) ([]Detection, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+columns+` FROM camera_detections WHERE id IN (
		SELECT id FROM (SELECT id, ROW_NUMBER() OVER (PARTITION BY camera ORDER BY started_at DESC, id DESC) AS n FROM camera_detections) WHERE n = 1)`)
	return collect(rows, err)
}

// SetStill records the size of a detection's still, 0 for none.
func (s *Store) SetStill(ctx context.Context, id, bytes int64) (Detection, error) {
	d, err := scan(s.db.QueryRowContext(ctx, `UPDATE camera_detections SET still_bytes = ? WHERE id = ? RETURNING `+columns, bytes, id))
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrNotFound
	}
	return d, err
}

// stillsOver lists the oldest stills to give up so the rest hold at most
// limit bytes.
func (s *Store) stillsOver(ctx context.Context, limit int64) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM (
		SELECT id, SUM(still_bytes) OVER (ORDER BY id DESC) AS held FROM camera_detections WHERE still_bytes > 0
	) WHERE held > ? ORDER BY id`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// OpenWatch starts a period of listening and returns its id.
func (s *Store) OpenWatch(ctx context.Context, now int64) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `INSERT INTO camera_watch (from_at, to_at) VALUES (?, ?) RETURNING id`, now, now).Scan(&id)
	return id, err
}

// ExtendWatch says that the gateway was still listening at now.
func (s *Store) ExtendWatch(ctx context.Context, id, now int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE camera_watch SET to_at = max(to_at, ?) WHERE id = ?`, now, id)
	return err
}

// Watched returns the periods of listening that touch [from, to), oldest
// first, those less than join apart made one.
func (s *Store) Watched(ctx context.Context, from, to, join int64) ([]Span, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT from_at, to_at FROM camera_watch WHERE to_at >= ? AND from_at < ? ORDER BY from_at`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Span{}
	for rows.Next() {
		var sp Span
		if err := rows.Scan(&sp.From, &sp.To); err != nil {
			return nil, err
		}
		if n := len(out); n > 0 && sp.From-out[n-1].To < join {
			out[n-1].To = max(out[n-1].To, sp.To)
			continue
		}
		out = append(out, sp)
	}
	return out, rows.Err()
}

// lastHeard is the end of the last period of listening, 0 without one.
func (s *Store) lastHeard(ctx context.Context) (int64, error) {
	var at sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT MAX(to_at) FROM camera_watch`).Scan(&at)
	return at.Int64, err
}

// expired lists the detections that began before cutoff, oldest first.
func (s *Store) expired(ctx context.Context, cutoff int64, limit int) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM camera_detections WHERE started_at < ? ORDER BY started_at LIMIT ?`, cutoff, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (s *Store) remove(ctx context.Context, ids []int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `DELETE FROM camera_detections WHERE id = ?`, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) removeWatchBefore(ctx context.Context, cutoff int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM camera_watch WHERE to_at < ?`, cutoff)
	return err
}

func (s *Store) countBefore(ctx context.Context, cutoff int64) (n int, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM camera_detections WHERE started_at < ?`, cutoff).Scan(&n)
	return n, err
}

// Totals are counts for a status line.
type Totals struct {
	Detections int
	Stills     int
	Bytes      int64
}

// Totals counts what is stored.
func (s *Store) Totals(ctx context.Context) (Totals, error) {
	var t Totals
	err := s.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM camera_detections), COUNT(*), COALESCE(SUM(still_bytes), 0)
		FROM camera_detections WHERE still_bytes > 0`).Scan(&t.Detections, &t.Stills, &t.Bytes)
	return t, err
}

func ms(t time.Time) int64 { return t.UnixMilli() }

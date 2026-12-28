package detections

import (
	"context"
	"database/sql"
	"errors"
)

// The time before the gateway listened, and the holes in it: the console's
// own list of events fills them (camera/backfill.go).

// consoleStill in still_bytes: the console has a picture of the event, to be
// fetched when somebody looks at it.
const consoleStill = -1

// PutPast records an event of the console's list. One already here only
// learns how it ended. added says the row is new.
func (s *Store) PutPast(ctx context.Context, e Event, now int64) (added bool, err error) {
	d, added, _, err := s.Put(ctx, e, now)
	if err != nil || !added {
		return false, err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE camera_detections SET still_bytes = ? WHERE id = ? AND still_bytes = 0`, consoleStill, d.ID)
	return true, err
}

// consoleEvent is the console's id of the event a picture is to be fetched
// for, ErrNotFound when it is not one of those.
func (s *Store) consoleEvent(ctx context.Context, id int64) (string, error) {
	var event string
	err := s.db.QueryRowContext(ctx, `SELECT event_id FROM camera_detections WHERE id = ? AND still_bytes = ?`, id, consoleStill).Scan(&event)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return event, err
}

// AddWatch says that everything in [from, to] is known.
func (s *Store) AddWatch(ctx context.Context, from, to int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO camera_watch (from_at, to_at) VALUES (?, ?)`, from, to)
	return err
}

// Unwatched returns the periods in [from, to) that nobody listened to and
// that were not filled, the latest first.
func (r *Recorder) Unwatched(ctx context.Context, from, to int64) ([]Span, error) {
	watched, err := r.Watched(ctx, from, to)
	if err != nil {
		return nil, err
	}
	var out []Span
	at := from
	for _, w := range append(watched, Span{From: to, To: to}) {
		if w.From-at >= joinSpans {
			out = append([]Span{{From: at, To: w.From}}, out...)
		}
		at = max(at, w.To)
	}
	return out, nil
}

// Cutoff is the time before which nothing is kept, in Unix milliseconds.
func (r *Recorder) Cutoff() int64 { return r.cutoff() }

// NextStart is when the camera's first detection at or after at began, 0
// for none.
func (s *Store) NextStart(ctx context.Context, camera string, at int64) (int64, error) {
	var start sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT MIN(started_at) FROM camera_detections WHERE camera = ? AND started_at >= ?`, camera, at).Scan(&start)
	return start.Int64, err
}

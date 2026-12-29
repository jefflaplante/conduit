package camera

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"time"

	"conduit/internal/camera/detections"
)

// The console remembers its events for as long as its recordings. What the
// gateway did not hear, before it was set up or while it was down, is read
// from there: slowly, the latest first, and only once.

const (
	backfillFirst = 20 * time.Second // after the start: people first
	backfillEvery = 10 * time.Minute
	backfillPause = 3 * time.Second // between two pages
	backfillPage  = 100
	// backfillBefore reaches back before a hole, for what was under way
	// when it began.
	backfillBefore = 10 * time.Minute
	backfillTries  = 3
)

type pastEvent struct {
	ID     string   `json:"id"`
	Camera string   `json:"camera"`
	Types  []string `json:"smartDetectTypes"`
	Start  float64  `json:"start"`
	End    *float64 `json:"end"`
}

// Backfill keeps the holes in rec filled until the service closes.
func (f *Footage) Backfill(rec *detections.Recorder) {
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		wait := f.fillFirst
		for {
			t := time.NewTimer(wait)
			select {
			case <-t.C:
			case <-f.ctx.Done():
				t.Stop()
				return
			}
			wait = backfillEvery
			n, err := f.fill(f.ctx, rec)
			if n > 0 {
				f.log.Info("cameras: read past detections from the console", "new", n)
			}
			if err != nil && f.ctx.Err() == nil {
				f.log.Warn("cameras: past detections were not read", "error", err)
			}
		}
	}()
}

// fill reads the events of every hole once.
func (f *Footage) fill(ctx context.Context, rec *detections.Recorder) (added int, err error) {
	cams, err := f.Cameras(ctx)
	if err != nil {
		return 0, err
	}
	oldest := int64(0)
	for _, c := range cams {
		if c.From > 0 && (oldest == 0 || c.From < oldest) {
			oldest = c.From
		}
	}
	if oldest == 0 {
		return 0, nil // nothing recorded
	}
	holes, err := rec.Unwatched(ctx, max(oldest, rec.Cutoff()), f.now().Add(-time.Minute).UnixMilli())
	if err != nil {
		return 0, err
	}
	for _, h := range holes {
		n, err := f.fillHole(ctx, rec, h)
		added += n
		if err != nil {
			return added, err
		}
	}
	return added, nil
}

func (f *Footage) fillHole(ctx context.Context, rec *detections.Recorder, h detections.Span) (added int, err error) {
	// Page by page towards the past. The end moves with what was read, so
	// an interrupted hole goes on where it stopped.
	from, to := h.From-backfillBefore.Milliseconds(), h.To
	fails := 0
	skip := 0
	for {
		var list []pastEvent
		a, err := f.ask(ctx, "events", url.Values{"start": {strconv.FormatInt(from, 10)}, "end": {strconv.FormatInt(to, 10)},
			"orderDirection": {"DESC"}, "withoutDescriptions": {"true"}, "limit": {strconv.Itoa(backfillPage)}, "offset": {strconv.Itoa(skip)}}, jsonLimit, false)
		if err == nil && json.Unmarshal(a.Body, &list) != nil {
			err = errUnreadable
		}
		if err != nil {
			if fails++; fails >= backfillTries || ctx.Err() != nil {
				return added, err
			}
			if !pause(ctx, backfillPause*time.Duration(fails*2)) {
				return added, ctx.Err()
			}
			continue
		}
		fails = 0
		last := to
		for _, e := range list {
			start := int64(e.Start)
			if start > 0 {
				last = min(last, start)
			}
			if !ValidID(e.ID) || !ValidID(e.Camera) || len(e.Types) == 0 || start <= 0 || e.End == nil {
				continue
			}
			isNew, err := rec.PutPast(ctx, detections.Event{ID: e.ID, Camera: e.Camera, Kinds: e.Types, Start: start, End: int64(*e.End)}, f.now().UnixMilli())
			if err != nil {
				return added, err
			}
			if isNew {
				added++
			}
		}
		if len(list) < backfillPage || last <= h.From {
			return added, rec.AddWatch(ctx, h.From, to)
		}
		if last < to {
			if err := rec.AddWatch(ctx, last, to); err != nil {
				return added, err
			}
			to, skip = last, 0
		} else {
			skip += len(list) // a page of one instant
		}
		if !pause(ctx, f.fillPause) {
			return added, ctx.Err()
		}
	}
}

func pause(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

package camera

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"time"
)

// The strip: small pictures of a day, one for each quarter of an hour, so
// that a client has something to show at once wherever somebody drags to.
// They are fetched only for a camera that is open, when nobody waits for
// anything else, and kept on disk: the past does not change.

const (
	// StripStep is how far apart they are.
	StripStep  = 15 * time.Minute
	stripWidth = 320
	stripFiles = 12_000 // about 150 MB
	stripWait  = 30 * time.Second
	stripName  = "strip" // under StripRoot
)

var stripFile = regexp.MustCompile(`^([A-Za-z0-9_-]{1,64})\.(\d{1,12})\.jpg$`)

func (f *Footage) stripDir() string { return filepath.Join(f.StripRoot, stripName) }

// StripStill is the small picture of the quarter of an hour that at is in,
// and the moment it shows.
func (f *Footage) StripStill(ctx context.Context, id string, at time.Time) ([]byte, time.Time, error) {
	if !ValidID(id) {
		return nil, at, ErrNotFound
	}
	at = at.Truncate(StripStep)
	if at.After(f.now().Add(-recordLag)) {
		return nil, at, ErrTooRecent
	}
	path := ""
	if f.StripRoot != "" {
		path = filepath.Join(f.stripDir(), id+"."+strconv.FormatInt(at.Unix(), 10)+".jpg")
		if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
			return data, at, nil
		}
	}
	ctx, cancel := context.WithTimeout(ctx, stripWait)
	defer cancel()
	// One at a time, whoever asks: the console has other things to do.
	select {
	case f.strips <- struct{}{}:
		defer func() { <-f.strips }()
	case <-ctx.Done():
		return nil, at, context.Cause(ctx)
	}
	if err := f.keep.idle(ctx); err != nil {
		return nil, at, err
	}
	data, err := f.fetchStill(ctx, pastKey{id, at.UnixMilli(), stripWidth}, false)
	if err != nil {
		return nil, at, err
	}
	if path != "" {
		if err := writeStrip(f.stripDir(), path, data); err != nil {
			f.log.Warn("cameras: a small picture was not kept", "error", err)
		}
	}
	return data, at, nil
}

func writeStrip(dir, path string, data []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".strip-*") // 0600
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// PruneStrip removes the small pictures from before cutoff and those whose
// recording the console has deleted, and the oldest when there are too many.
// With dryRun it only counts.
func (f *Footage) PruneStrip(cutoff time.Time, dryRun bool) (gone int, err error) {
	if f.StripRoot == "" {
		return 0, nil
	}
	entries, err := os.ReadDir(f.stripDir())
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	oldest := map[string]int64{}
	f.mu.Lock()
	for _, c := range f.cams {
		oldest[c.ID] = c.From / 1000
	}
	f.mu.Unlock()
	type kept struct {
		name string
		at   int64
	}
	var keep []kept
	var drop []string
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		m := stripFile.FindStringSubmatch(e.Name())
		if m == nil {
			// What an interrupted write left. Anything else stays.
			if info, err := e.Info(); err == nil && len(e.Name()) > 7 && e.Name()[:7] == ".strip-" && time.Since(info.ModTime()) > time.Hour {
				drop = append(drop, e.Name())
			}
			continue
		}
		at, _ := strconv.ParseInt(m[2], 10, 64)
		if at < cutoff.Unix() || at < oldest[m[1]] {
			drop = append(drop, e.Name())
			continue
		}
		keep = append(keep, kept{e.Name(), at})
	}
	if over := len(keep) - stripFiles; over > 0 {
		slices.SortFunc(keep, func(a, b kept) int { return int(a.at - b.at) })
		for _, k := range keep[:over] {
			drop = append(drop, k.name)
		}
	}
	if dryRun {
		return len(drop), nil
	}
	for _, name := range drop {
		if rerr := os.Remove(filepath.Join(f.stripDir(), name)); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			err = rerr
			continue
		}
		gone++
	}
	return gone, err
}

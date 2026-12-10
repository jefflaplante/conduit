// Package logrotate rotates append-only log files by size (stdlib only).
//
// A file rotates when the next append would take it past MaxBytes:
// path.N-1 becomes path.N (the oldest is dropped), ..., path becomes
// path.1, and the append goes to a fresh path. Rotation happens inside the
// writer, under its mutex, so it is safe against every appender that goes
// through the same Writer. It is not safe against another process
// appending to the same file: each file here has exactly one writer process.
package logrotate

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"sync"
)

// Shift rotates path: path.(generations-1) -> path.generations, ...,
// path -> path.1. The oldest generation is dropped. A missing file at any
// step is skipped. generations < 1 truncates nothing and removes path.
func Shift(path string, generations int) error {
	if generations < 1 {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.Remove(path + "." + strconv.Itoa(generations)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("rotate %s: %w", path, err)
	}
	for i := generations - 1; i >= 1; i-- {
		from := path + "." + strconv.Itoa(i)
		if err := os.Rename(from, path+"."+strconv.Itoa(i+1)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("rotate %s: %w", path, err)
		}
	}
	if err := os.Rename(path, path+".1"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("rotate %s: %w", path, err)
	}
	return nil
}

// Generations returns path's existing rotated files, oldest first, then
// path itself if it exists (the order to read them in).
func Generations(path string, generations int) []string {
	var out []string
	for i := generations; i >= 1; i-- {
		p := path + "." + strconv.Itoa(i)
		if _, err := os.Lstat(p); err == nil {
			out = append(out, p)
		}
	}
	if _, err := os.Lstat(path); err == nil {
		out = append(out, path)
	}
	return out
}

// Writer appends lines to a size-rotated file, mode 0600 in a 0700
// directory. The file is opened for each append (no handle is kept), so a
// rotation or an outside rename never leaves a writer on an old file.
type Writer struct {
	Path        string
	MaxBytes    int64
	Generations int

	mu sync.Mutex
}

// New returns a Writer for path.
func New(path string, maxBytes int64, generations int) *Writer {
	return &Writer{Path: path, MaxBytes: maxBytes, Generations: generations}
}

// Append writes p (one or more complete lines) to the file, rotating first
// when p would take a non-empty file past MaxBytes.
func (w *Writer) Append(p []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(w.Path), 0o700); err != nil {
		return err
	}
	// A failed shift still appends (to the live file: the entry is kept)
	// and reports the shift error.
	var shiftErr error
	if st, err := os.Stat(w.Path); err == nil && st.Size() > 0 && w.MaxBytes > 0 && st.Size()+int64(len(p)) > w.MaxBytes {
		shiftErr = Shift(w.Path, w.Generations)
	}
	f, err := os.OpenFile(w.Path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return errors.Join(shiftErr, err)
	}
	if _, err := f.Write(p); err != nil {
		f.Close()
		return errors.Join(shiftErr, err)
	}
	return errors.Join(shiftErr, f.Close())
}

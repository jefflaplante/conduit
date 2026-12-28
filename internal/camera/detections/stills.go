package detections

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// DirName is the stills' directory under the data directory (0700, files
// 0600). Backups leave it out (backup/statedir): the pictures are large,
// private and gone within weeks anyway.
const DirName = "camera-stills"

type stills struct{ dir string }

func (s stills) path(id int64) string {
	return filepath.Join(s.dir, strconv.FormatInt(id, 10)+".jpg")
}

func (s stills) write(id int64, data []byte) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(s.dir, 0o700); err != nil { //nolint:gosec // a directory, for its owner alone
		return err
	}
	tmp, err := os.CreateTemp(s.dir, ".still-*") // 0600
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), s.path(id))
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

func (s stills) read(id int64) ([]byte, error) {
	data, err := os.ReadFile(s.path(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	return data, err
}

func (s stills) remove(id int64) error {
	if err := os.Remove(s.path(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

var stillName = regexp.MustCompile(`^(\d{1,18})\.jpg$`)

// strays removes the pictures of detections that known does not hold, and
// what an interrupted write left. Anything else in the directory stays.
func (s stills) strays(known func(id int64) bool) error {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		stray := false
		if strings.HasPrefix(e.Name(), ".still-") {
			info, err := e.Info()
			stray = err == nil && time.Since(info.ModTime()) > time.Hour
		}
		if m := stillName.FindStringSubmatch(e.Name()); m != nil {
			id, _ := strconv.ParseInt(m[1], 10, 64)
			stray = !known(id)
		}
		if stray {
			_ = os.Remove(filepath.Join(s.dir, e.Name()))
		}
	}
	return nil
}

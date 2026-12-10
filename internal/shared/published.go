package shared

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// Owner-published household notes (multi-user design 6.2): one Markdown
// file, <data_dir>/members/shared/published.md, written only by the owner
// (`conduit member published`, or the owner's agent through Shared with
// kind=published) and shown read-only in members' prompts. It starts
// absent and nothing writes it on its own: it is never generated from the
// owner's memory.

// ErrPublishedTooLarge refuses a published.md over the limit.
var ErrPublishedTooLarge = errors.New("the published household notes are larger than the limit")

// ReadPublished returns published.md in dir ("" when absent). Only a
// regular file is read, and at most max bytes (a larger file reads as
// its first max bytes).
func ReadPublished(dir string, max int) (string, error) {
	if ok, err := checkDir(filepath.Dir(dir)); err != nil || !ok {
		return "", err
	}
	if ok, err := checkDir(dir); err != nil || !ok {
		return "", err
	}
	path := filepath.Join(dir, PublishedFile)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", PublishedFile)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, int64(max)))
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// WritePublished replaces published.md in dir with text (cleaned of
// control characters); "" removes it. It returns the bytes written.
func WritePublished(dir, text string, max int) (int, error) {
	text, err := CleanText(text)
	if err != nil {
		return 0, err
	}
	if len(text) > max {
		return 0, fmt.Errorf("%w (%d bytes)", ErrPublishedTooLarge, max)
	}
	path := filepath.Join(dir, PublishedFile)
	if text == "" {
		if ok, err := checkDir(dir); err != nil || !ok {
			return 0, err
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return 0, err
		}
		return 0, nil
	}
	if err := ensureDir(dir); err != nil {
		return 0, err
	}
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return 0, fmt.Errorf("%s is not a regular file", PublishedFile)
	}
	tmp, err := os.CreateTemp(dir, ".published-*.md")
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return 0, err
	}
	if _, err := tmp.WriteString(text); err != nil {
		tmp.Close()
		return 0, err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return 0, err
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	return len(text), os.Rename(tmp.Name(), path)
}

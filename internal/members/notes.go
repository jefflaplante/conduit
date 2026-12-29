package members

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Member notes and profile (multi-user design 5.2, phase 2). A member's
// notes are Markdown files in <data_dir>/members/<id>/notes/ and the
// profile is <data_dir>/members/<id>/profile.md: outside the workspace, so
// the owner's indexer, search and file tools never see them (AUTO-1).
//
// A note is named, never addressed by path: a name is lower-case letters,
// digits, '-' and '_' (spaces become '-', a trailing ".md" is dropped), so
// "../x", "/etc/passwd" or "a/b" are refused before any file is touched.
// The member directory and the notes directory must be real directories
// and a note a regular file; symlinks are refused, so a link planted on
// the host cannot point a member's note at someone else's file.
//
// Nothing is created until the first write (NULL-1: reading a member's
// empty notes creates no directory). Every cap in Limits is checked before
// a write and refused with an error that names it.

// Notes errors (errors.Is-comparable). Their text is shown to the model.
var (
	ErrNoteName     = errors.New("a note name is 1-64 lower-case letters, digits, '-' or '_' (no paths)")
	ErrNoteNotFound = errors.New("no such note")
	ErrNoteTooLarge = errors.New("the note is larger than this member's limit")
	ErrTooManyNotes = errors.New("this member has as many notes as the limit allows; delete one first")
	ErrStoreFull    = errors.New("this member's memory is full (store size limit); delete notes or memories first")
	ErrNoteContent  = errors.New("note text must be valid UTF-8 without NUL characters")
	ErrNotDirectory = errors.New("member storage is not a plain directory")
)

const (
	notesDir = "notes"
	// searchIndexFile (internal/memberindex) is derived from the rest and
	// bounded by itself: it does not count against MaxStoreBytes.
	searchIndexFile = "search-index.db"
	profileFile     = "profile.md"
	noteExt         = ".md"
	tempPrefix      = ".tmp-"
)

var noteNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// NoteName normalizes a name the model gave ("Shopping List.md" becomes
// "shopping-list") and checks it.
func NoteName(raw string) (string, error) {
	n := strings.ToLower(strings.TrimSpace(raw))
	n = strings.TrimSuffix(n, noteExt)
	n = strings.Join(strings.Fields(n), "-")
	if !noteNameRe.MatchString(n) {
		return "", fmt.Errorf("%w: %q", ErrNoteName, raw)
	}
	return n, nil
}

// NoteInfo describes one note.
type NoteInfo struct {
	Name    string    `json:"name"`
	Bytes   int       `json:"bytes"`
	Updated time.Time `json:"updated"`
}

// NoteHit is one search match.
type NoteHit struct {
	Name    string `json:"name"`
	Snippet string `json:"snippet"`
	Matches int    `json:"matches"`
}

// Notes is one member's notes and profile. It holds no open files; every
// call works on the directory afresh, so it may be built per call.
type Notes struct {
	dir string // the member directory
	lim Limits
}

// NewNotes returns the notes of the member whose directory is memberDir,
// with lim's caps (defaults filled in).
func NewNotes(memberDir string, lim Limits) *Notes {
	return &Notes{dir: memberDir, lim: lim.Effective()}
}

// Notes returns member m's notes.
func (s *Store) Notes(m Member) *Notes { return NewNotes(s.MemberDir(m.ID), m.Limits) }

// notesLocks serializes writers per member directory: a turn's parallel
// tool calls (two appends) must not lose an update.
var notesLocks sync.Map // dir -> *sync.Mutex

func (n *Notes) lock() func() {
	v, _ := notesLocks.LoadOrStore(n.dir, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (n *Notes) notesPath() string { return filepath.Join(n.dir, notesDir) }

// checkDir reports whether path is absent (exists=false) or a real
// directory; anything else (a symlink, a file) is refused.
func checkDir(path string) (exists bool, err error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
		return false, fmt.Errorf("%w: %s", ErrNotDirectory, filepath.Base(path))
	}
	return true, nil
}

// readDirs checks the member and notes directories for reading; ok is
// false when there is nothing to read.
func (n *Notes) readDirs() (ok bool, err error) {
	if ok, err := checkDir(n.dir); !ok || err != nil {
		return false, err
	}
	return checkDir(n.notesPath())
}

// ensureDir creates path (mode 0700) when absent and checks it.
func ensureDir(path string) error {
	ok, err := checkDir(path)
	if err != nil || ok {
		return err
	}
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	_, err = checkDir(path)
	return err
}

// readRegular reads path when it is a regular file (not a symlink).
func readRegular(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%w: %s is not a plain file", ErrNotDirectory, filepath.Base(path))
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !os.SameFile(info, opened) {
		return "", fmt.Errorf("%s changed while being read", filepath.Base(path))
	}
	raw, err := io.ReadAll(io.LimitReader(f, 1<<20))
	return string(raw), err
}

// writeAtomic replaces path with content (0600) through a temp file in the
// same directory; a rename replaces a symlink itself, never its target.
func writeAtomic(path, content string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), tempPrefix+"*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func checkContent(s string) error {
	if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
		return ErrNoteContent
	}
	return nil
}

// pluginDataDir is where the member's own plugin instances keep their
// files, inside the member's directory (plugins.MemberDataRoot).
const pluginDataDir = "plugin-data"

// DirBytes is the total size of the regular files under dir (0 when dir
// does not exist). Symlinks are not followed or counted, and neither is
// what the member's own plugins keep (plugin-data, pluginDataDir): the
// byte limit is for their notes and memory.
func DirBytes(dir string) (int64, error) {
	var total int64
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() && path == filepath.Join(dir, pluginDataDir) {
			return filepath.SkipDir
		}
		if d.Type().IsRegular() && !strings.HasPrefix(d.Name(), searchIndexFile) {
			info, err := d.Info()
			if err != nil {
				return nil // removed while walking
			}
			total += info.Size()
		}
		return nil
	})
	return total, err
}

// List returns the notes, by name.
func (n *Notes) List() ([]NoteInfo, error) {
	ok, err := n.readDirs()
	if err != nil || !ok {
		return nil, err
	}
	entries, err := os.ReadDir(n.notesPath())
	if err != nil {
		return nil, err
	}
	var out []NoteInfo
	for _, e := range entries {
		name, isNote := strings.CutSuffix(e.Name(), noteExt)
		if !isNote || !e.Type().IsRegular() || !noteNameRe.MatchString(name) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, NoteInfo{Name: name, Bytes: int(info.Size()), Updated: info.ModTime().UTC()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Read returns the note's text.
func (n *Notes) Read(raw string) (string, error) {
	name, err := NoteName(raw)
	if err != nil {
		return "", err
	}
	ok, err := n.readDirs()
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("%w: %s", ErrNoteNotFound, name)
	}
	text, err := readRegular(filepath.Join(n.notesPath(), name+noteExt))
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%w: %s", ErrNoteNotFound, name)
	}
	return text, err
}

// Write replaces (or creates) the note and returns its new size.
func (n *Notes) Write(raw, content string) (int, error) {
	return n.put(raw, func(string) string { return content })
}

// Append adds content to the end of the note (creating it), on a new line,
// and returns its new size.
func (n *Notes) Append(raw, content string) (int, error) {
	return n.put(raw, func(old string) string {
		if old == "" || strings.HasSuffix(old, "\n") {
			return old + content
		}
		return old + "\n" + content
	})
}

func (n *Notes) put(raw string, next func(old string) string) (int, error) {
	name, err := NoteName(raw)
	if err != nil {
		return 0, err
	}
	unlock := n.lock()
	defer unlock()
	if err := ensureDir(n.dir); err != nil {
		return 0, err
	}
	if err := ensureDir(n.notesPath()); err != nil {
		return 0, err
	}
	path := filepath.Join(n.notesPath(), name+noteExt)
	old, err := readRegular(path)
	exists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	content := next(old)
	if err := checkContent(content); err != nil {
		return 0, err
	}
	if len(content) > n.lim.MaxNoteBytes {
		return 0, fmt.Errorf("%w (%d of %d bytes)", ErrNoteTooLarge, len(content), n.lim.MaxNoteBytes)
	}
	if !exists {
		list, err := n.List()
		if err != nil {
			return 0, err
		}
		if len(list) >= n.lim.MaxNotes {
			return 0, fmt.Errorf("%w (%d)", ErrTooManyNotes, n.lim.MaxNotes)
		}
	}
	if err := n.checkStore(int64(len(content) - len(old))); err != nil {
		return 0, err
	}
	if err := writeAtomic(path, content); err != nil {
		return 0, err
	}
	return len(content), nil
}

// checkStore refuses a write that grows the member directory past
// MaxStoreBytes. Shrinking writes always pass.
func (n *Notes) checkStore(growth int64) error {
	if growth <= 0 {
		return nil
	}
	used, err := DirBytes(n.dir)
	if err != nil {
		return err
	}
	if used+growth > n.lim.MaxStoreBytes {
		return fmt.Errorf("%w (%d of %d bytes)", ErrStoreFull, used, n.lim.MaxStoreBytes)
	}
	return nil
}

// Delete removes the note.
func (n *Notes) Delete(raw string) error {
	name, err := NoteName(raw)
	if err != nil {
		return err
	}
	unlock := n.lock()
	defer unlock()
	ok, err := n.readDirs()
	if err != nil {
		return err
	}
	path := filepath.Join(n.notesPath(), name+noteExt)
	if ok {
		info, lerr := os.Lstat(path)
		switch {
		case lerr == nil && !info.Mode().IsRegular():
			return fmt.Errorf("%w: %s is not a plain file", ErrNotDirectory, name)
		case lerr == nil:
			return os.Remove(path)
		case !errors.Is(lerr, fs.ErrNotExist):
			return lerr
		}
	}
	return fmt.Errorf("%w: %s", ErrNoteNotFound, name)
}

// maxSearchTerms bounds the work of one search.
const maxSearchTerms = 8

// Search returns the notes that contain any of the query's words (case
// folded), best first, with a snippet around the first match. It is a
// scan: the caps bound it to MaxNotes files of MaxNoteBytes each.
func (n *Notes) Search(query string, limit int) ([]NoteHit, error) {
	terms := strings.Fields(strings.ToLower(query))
	if len(terms) == 0 {
		return nil, nil
	}
	if len(terms) > maxSearchTerms {
		terms = terms[:maxSearchTerms]
	}
	if limit <= 0 || limit > 50 {
		limit = 10
	}
	list, err := n.List()
	if err != nil {
		return nil, err
	}
	var hits []NoteHit
	for _, info := range list {
		text, err := readRegular(filepath.Join(n.notesPath(), info.Name+noteExt))
		if err != nil {
			continue
		}
		lower := strings.ToLower(text)
		count, first := 0, -1
		for _, term := range terms {
			if c := strings.Count(lower, term) + strings.Count(info.Name, term); c > 0 {
				count += c
				if i := strings.Index(lower, term); i >= 0 && (first < 0 || i < first) {
					first = i
				}
			}
		}
		if count == 0 {
			continue
		}
		hits = append(hits, NoteHit{Name: info.Name, Matches: count, Snippet: snippet(text, first)})
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Matches > hits[j].Matches })
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

// snippet returns up to about 200 bytes of text around byte offset at,
// cut on rune boundaries.
func snippet(text string, at int) string {
	if at < 0 {
		at = 0
	}
	start, end := max(0, at-80), min(len(text), at+120)
	for start > 0 && !utf8.RuneStart(text[start]) {
		start--
	}
	for end < len(text) && !utf8.RuneStart(text[end]) {
		end++
	}
	s := strings.TrimSpace(text[start:end])
	if start > 0 {
		s = "…" + s
	}
	if end < len(text) {
		s += "…"
	}
	return s
}

// Profile returns the member's profile ("" when there is none).
func (n *Notes) Profile() (string, error) {
	if ok, err := checkDir(n.dir); err != nil || !ok {
		return "", err
	}
	text, err := readRegular(filepath.Join(n.dir, profileFile))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return text, err
}

// SetProfile replaces the profile ("" removes it) and returns its size.
func (n *Notes) SetProfile(content string) (int, error) {
	if err := checkContent(content); err != nil {
		return 0, err
	}
	if len(content) > n.lim.MaxProfileBytes {
		return 0, fmt.Errorf("%w (profile: %d of %d bytes)", ErrNoteTooLarge, len(content), n.lim.MaxProfileBytes)
	}
	unlock := n.lock()
	defer unlock()
	path := filepath.Join(n.dir, profileFile)
	if strings.TrimSpace(content) == "" {
		ok, err := checkDir(n.dir)
		if err != nil || !ok {
			return 0, err
		}
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
			return 0, os.Remove(path)
		}
		return 0, nil
	}
	if err := ensureDir(n.dir); err != nil {
		return 0, err
	}
	old, err := readRegular(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	if err := n.checkStore(int64(len(content) - len(old))); err != nil {
		return 0, err
	}
	if err := writeAtomic(path, content); err != nil {
		return 0, err
	}
	return len(content), nil
}

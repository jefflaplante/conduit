package members

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestNoteName(t *testing.T) {
	for raw, want := range map[string]string{
		"groceries": "groceries", "Shopping List.md": "shopping-list", " a_b-1 ": "a_b-1",
	} {
		if got, err := NoteName(raw); err != nil || got != want {
			t.Errorf("NoteName(%q) = %q, %v", raw, got, err)
		}
	}
	for _, raw := range []string{"", "../x", "/etc/passwd", "a/b", `a\b`, ".hidden", "..", "x\x00y",
		"profile/../../USER", strings.Repeat("a", 65), "-lead", "ünï"} {
		if _, err := NoteName(raw); !errors.Is(err, ErrNoteName) {
			t.Errorf("NoteName(%q) accepted", raw)
		}
	}
}

func TestNotesCRUDAndNoCreateOnRead(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "m_ana")
	n := NewNotes(dir, Limits{})
	if l, err := n.List(); err != nil || len(l) != 0 {
		t.Fatalf("List = %v %v", l, err)
	}
	if _, err := n.Read("x"); !errors.Is(err, ErrNoteNotFound) {
		t.Fatalf("Read = %v", err)
	}
	if p, err := n.Profile(); err != nil || p != "" {
		t.Fatalf("Profile = %q %v", p, err)
	}
	if hits, err := n.Search("x", 5); err != nil || len(hits) != 0 {
		t.Fatalf("Search = %v %v", hits, err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("reading created the member directory")
	}

	if _, err := n.Write("Groceries", "milk\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Append("groceries", "eggs"); err != nil {
		t.Fatal(err)
	}
	if got, _ := n.Read("groceries.md"); got != "milk\neggs" {
		t.Fatalf("Read = %q", got)
	}
	info, err := os.Stat(filepath.Join(dir, "notes"))
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("notes dir mode %v %v", info, err)
	}
	fi, _ := os.Stat(filepath.Join(dir, "notes", "groceries.md"))
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("note mode %v", fi.Mode())
	}
	hits, err := n.Search("EGGS bread", 5)
	if err != nil || len(hits) != 1 || hits[0].Name != "groceries" || !strings.Contains(hits[0].Snippet, "eggs") {
		t.Fatalf("Search = %+v %v", hits, err)
	}
	if _, err := n.SetProfile("Prefers metric units."); err != nil {
		t.Fatal(err)
	}
	if p, _ := n.Profile(); p != "Prefers metric units." {
		t.Fatalf("Profile = %q", p)
	}
	if l, _ := n.List(); len(l) != 1 {
		t.Fatalf("profile listed as a note: %v", l)
	}
	if err := n.Delete("groceries"); err != nil {
		t.Fatal(err)
	}
	if err := n.Delete("groceries"); !errors.Is(err, ErrNoteNotFound) {
		t.Fatalf("second Delete = %v", err)
	}
	if _, err := n.SetProfile(""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "profile.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("empty profile kept")
	}
}

func TestNotesLimits(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "m_ana")
	n := NewNotes(dir, Limits{MaxNotes: 2, MaxNoteBytes: 10, MaxProfileBytes: 5, MaxStoreBytes: 15})
	if _, err := n.Write("a", strings.Repeat("x", 11)); !errors.Is(err, ErrNoteTooLarge) {
		t.Fatalf("oversized note: %v", err)
	}
	if _, err := n.Write("a", "1234567890"); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Append("a", "1"); !errors.Is(err, ErrNoteTooLarge) {
		t.Fatalf("append past cap: %v", err)
	}
	if _, err := n.Write("b", "123456"); !errors.Is(err, ErrStoreFull) {
		t.Fatalf("store cap: %v", err)
	}
	if _, err := n.Write("b", "12345"); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Write("c", ""); !errors.Is(err, ErrTooManyNotes) {
		t.Fatalf("count cap: %v", err)
	}
	if _, err := n.Write("a", "1"); err != nil { // shrinking is always fine
		t.Fatal(err)
	}
	if _, err := n.SetProfile("123456"); !errors.Is(err, ErrNoteTooLarge) {
		t.Fatalf("profile cap: %v", err)
	}
	if _, err := n.Write("a", "bad\x00"); !errors.Is(err, ErrNoteContent) {
		t.Fatalf("NUL accepted: %v", err)
	}
	if _, err := n.Write("a", string([]byte{0xff})); !errors.Is(err, ErrNoteContent) {
		t.Fatalf("invalid UTF-8 accepted: %v", err)
	}
}

// A symlink planted in a member's notes (or as the notes directory) never
// lets a note read or overwrite a file outside it.
func TestNotesRefuseSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "USER.md")
	if err := os.WriteFile(outside, []byte("CANARY-OWNER-USER"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "m_ana")
	n := NewNotes(dir, Limits{})
	if _, err := n.Write("seed", "x"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "notes", "evil.md")); err != nil {
		t.Fatal(err)
	}
	if got, err := n.Read("evil"); err == nil || strings.Contains(got, "CANARY") {
		t.Fatalf("read through a symlink: %q %v", got, err)
	}
	if hits, _ := n.Search("canary", 10); len(hits) != 0 {
		t.Fatalf("search followed a symlink: %v", hits)
	}
	if _, err := n.Append("evil", "y"); err == nil {
		t.Fatal("append through a symlink")
	}
	if raw, _ := os.ReadFile(outside); string(raw) != "CANARY-OWNER-USER" {
		t.Fatalf("outside file changed: %q", raw)
	}

	// The notes directory itself replaced by a link.
	dir2 := filepath.Join(root, "m_bo")
	if err := os.MkdirAll(dir2, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, filepath.Join(dir2, "notes")); err != nil {
		t.Fatal(err)
	}
	n2 := NewNotes(dir2, Limits{})
	if _, err := n2.List(); !errors.Is(err, ErrNotDirectory) {
		t.Fatalf("List via linked dir: %v", err)
	}
	if _, err := n2.Write("USER", "pwned"); !errors.Is(err, ErrNotDirectory) {
		t.Fatalf("Write via linked dir: %v", err)
	}
	if raw, _ := os.ReadFile(outside); string(raw) != "CANARY-OWNER-USER" {
		t.Fatalf("outside file changed: %q", raw)
	}
	// A linked profile is not read either.
	if err := os.Symlink(outside, filepath.Join(dir2, "profile.md")); err != nil {
		t.Fatal(err)
	}
	if p, err := n2.Profile(); err == nil || strings.Contains(p, "CANARY") {
		t.Fatalf("profile through a symlink: %q %v", p, err)
	}
}

func TestNotesConcurrentAppends(t *testing.T) {
	n := NewNotes(filepath.Join(t.TempDir(), "m_ana"), Limits{})
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := n.Append("log", "line"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	got, _ := n.Read("log")
	if c := strings.Count(got, "line"); c != 20 {
		t.Fatalf("%d lines after 20 appends", c)
	}
}

func TestLimitsMemoryDefaults(t *testing.T) {
	l := Limits{}.Effective()
	if l.MaxNotes != DefaultMaxNotes || l.MaxNoteBytes != DefaultMaxNoteBytes || l.MaxBrainEntries != DefaultMaxBrainEntries ||
		l.MaxStoreBytes != DefaultMaxStoreBytes || l.MaxProfileBytes != DefaultMaxProfileBytes {
		t.Fatalf("defaults = %+v", l)
	}
}

// Review M1: memory is opt-in per member; an entry without the field
// (written before phase 2) has it off; SetMemory flips it.
func TestMemorySwitch(t *testing.T) {
	f, err := parse([]byte(`{"version":1,"members":[{"id":"m_ana","display_name":"Ana","kind":"member","created_at":"2026-01-01T00:00:00Z"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if m, _ := f.Get("m_ana"); m.Limits.Memory {
		t.Fatal("an entry without the field has memory on")
	}
	if err := f.SetMemory("m_ana", true); err != nil {
		t.Fatal(err)
	}
	if m, _ := f.Get("m_ana"); !m.Limits.Memory {
		t.Fatal("SetMemory did not turn memory on")
	}
	if err := f.SetMemory("m_bo", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetMemory on a missing member: %v", err)
	}
	root := t.TempDir()
	if err := Save(Path(root), f); err != nil {
		t.Fatal(err)
	}
	s := NewStore(root)
	if m, err := s.Check("m_ana"); err != nil || !m.Limits.Memory {
		t.Fatalf("Check = %+v %v", m, err)
	}
}

// Review L2: parallel writes of new notes never pass MaxNotes or
// MaxStoreBytes between check and write.
func TestNotesParallelCaps(t *testing.T) {
	n := NewNotes(filepath.Join(t.TempDir(), "m_ana"), Limits{MaxNotes: 3})
	var mu sync.Mutex
	ok := 0
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := n.Write(strings.Repeat("a", 1+i)+"x", "body"); err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if l, _ := n.List(); ok != 3 || len(l) != 3 {
		t.Fatalf("%d writes succeeded, %d notes; cap 3", ok, len(l))
	}
}

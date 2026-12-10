package shared

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"conduit/internal/database"
	"conduit/internal/principal"

	_ "modernc.org/sqlite"
)

var (
	ana, _ = principal.Member("m_ana")
	bo, _  = principal.Member("m_bo")
	now    = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	caps   = Caps{MaxItems: 20, MaxItemBytes: 1000, MaxBytes: 5000, MaxStoreBytes: 1 << 20}
)

func openTest(t *testing.T) (*Store, string) {
	t.Helper()
	dir := Dir(filepath.Join(t.TempDir(), "members"))
	s, err := Open(dir, database.BuildDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, dir
}

func mustCreate(t *testing.T, s *Store, p principal.Principal, in NewItem) Item {
	t.Helper()
	it, err := s.Create(context.Background(), p, in, caps, now)
	if err != nil {
		t.Fatal(err)
	}
	return it
}

func TestOpenCreatesPrivateStore(t *testing.T) {
	_, dir := openTest(t)
	if !Exists(dir) {
		t.Fatal("no shared.db")
	}
	for _, p := range []string{filepath.Dir(dir), dir} {
		info, err := os.Stat(p)
		if err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("%s mode %v %v", p, info.Mode(), err)
		}
	}
	info, _ := os.Stat(filepath.Join(dir, DBFile))
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("db mode %v", info.Mode())
	}
}

func TestOpenRefusesSymlinkedDir(t *testing.T) {
	root := t.TempDir()
	members := filepath.Join(root, "members")
	if err := os.Mkdir(members, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(members, DirName)); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(Dir(members), database.BuildDSN); !errors.Is(err, ErrNotDirectory) {
		t.Fatalf("symlinked household dir opened: %v", err)
	}
}

// Audience is enforced on every read and every change, and an item the
// caller cannot see is reported exactly like one that does not exist.
func TestAudienceEnforced(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	private := mustCreate(t, s, principal.Owner, NewItem{Kind: KindNote, Title: "plumber", Body: "CANARY-SECRET tuesday", Audience: []string{"m_ana"}})
	list := mustCreate(t, s, principal.Owner, NewItem{Kind: KindList, Title: "plumber tools", Audience: []string{"owner", "m_ana"}})
	if _, err := s.AppendItem(ctx, ana, list.ID, "plumber wrench CANARY-SECRET", caps, now); err != nil {
		t.Fatal(err)
	}
	everyone := mustCreate(t, s, ana, NewItem{Kind: KindNote, Title: "plumber visit", Body: "public"})
	if !regexp.MustCompile(`^sh_[0-9a-f]{24}$`).MatchString(private.ID) || private.ID == list.ID {
		t.Fatalf("ids %q %q", private.ID, list.ID)
	}
	if strings.Join(private.Audience, ",") != "m_ana" || strings.Join(everyone.Audience, ",") != AudienceAll {
		t.Fatalf("audiences %v %v", private.Audience, everyone.Audience)
	}

	// Bo sees only the item for everyone.
	got, err := s.List(ctx, bo, "", 0)
	if err != nil || len(got) != 1 || got[0].ID != everyone.ID {
		t.Fatalf("bo list %+v %v", got, err)
	}
	hits, err := s.Search(ctx, bo, "plumber CANARY-SECRET wrench", 0)
	if err != nil || len(hits) != 1 || hits[0].ID != everyone.ID {
		t.Fatalf("bo search %+v %v", hits, err)
	}
	_, missing := s.Get(ctx, bo, "sh_000000000000000000000000")
	for _, id := range []string{private.ID, list.ID} {
		_, err := s.Get(ctx, bo, id)
		if !errors.Is(err, ErrNotFound) || err.Error() != missing.Error() {
			t.Fatalf("bo get %s: %v (missing: %v)", id, err, missing)
		}
		title := "x"
		for _, err := range []error{
			func() error { _, e := s.Update(ctx, bo, id, Update{Title: &title}, caps, now); return e }(),
			func() error { _, e := s.Delete(ctx, bo, id, now); return e }(),
			func() error { _, e := s.AppendItem(ctx, bo, id, "x", caps, now); return e }(),
		} {
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("bo change %s: %v", id, err)
			}
		}
	}
	full, _ := s.Get(ctx, ana, list.ID)
	if len(full.Entries) != 1 {
		t.Fatalf("entries %+v", full)
	}
	if _, err := s.CheckItem(ctx, bo, full.Entries[0].ID, true, now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bo ticked an invisible entry: %v", err)
	}

	// Ana sees all three; the owner sees what the owner wrote and the item
	// for everyone; search is scoped before LIMIT (limit 1 still finds the
	// one visible match).
	if got, _ := s.List(ctx, ana, "", 0); len(got) != 3 {
		t.Fatalf("ana list %d", len(got))
	}
	if hits, _ := s.Search(ctx, bo, "plumber", 1); len(hits) != 1 || hits[0].ID != everyone.ID {
		t.Fatalf("scoped search with limit 1: %+v", hits)
	}
	if got, _ := s.List(ctx, principal.System, "", 0); len(got) != 1 {
		t.Fatalf("system sees %d", len(got))
	}
}

func TestChangeRules(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	note := mustCreate(t, s, ana, NewItem{Kind: KindNote, Title: "trash day", Body: "monday"})
	text := "tuesday"
	// Bo can see it but not change it.
	if _, err := s.Update(ctx, bo, note.ID, Update{Body: &text}, caps, now); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("bo edit: %v", err)
	}
	if _, err := s.Delete(ctx, bo, note.ID, now); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("bo delete: %v", err)
	}
	// Only the author changes the audience, even the owner may not.
	aud := []string{"m_bo"}
	if _, err := s.Update(ctx, principal.Owner, note.ID, Update{Audience: &aud}, caps, now); !errors.Is(err, ErrAudienceOnly) {
		t.Fatalf("owner audience: %v", err)
	}
	// The owner may edit; the item stays Ana's and records the editor.
	it, err := s.Update(ctx, principal.Owner, note.ID, Update{Body: &text}, caps, now)
	if err != nil || it.Author != "m_ana" || it.UpdatedBy != "owner" || it.Body != "tuesday" {
		t.Fatalf("owner edit %+v %v", it, err)
	}
	if it, err = s.Update(ctx, ana, note.ID, Update{Audience: &aud}, caps, now); err != nil || strings.Join(it.Audience, ",") != "m_bo" {
		t.Fatalf("ana audience %+v %v", it, err)
	}
	// List entries: anyone in the audience adds and ticks; the list's
	// author removes anyone's entry.
	list := mustCreate(t, s, ana, NewItem{Kind: KindList, Title: "groceries"})
	l, err := s.AppendItem(ctx, bo, list.ID, "milk", caps, now)
	if err != nil || len(l.Entries) != 1 || l.Entries[0].Author != "m_bo" {
		t.Fatalf("append %+v %v", l, err)
	}
	if l, err = s.CheckItem(ctx, ana, l.Entries[0].ID, true, now); err != nil || !l.Entries[0].Checked {
		t.Fatalf("check %+v %v", l, err)
	}
	if _, err := s.CheckItem(ctx, ana, list.ID, true, now); !errors.Is(err, ErrNotEntry) {
		t.Fatalf("check a list: %v", err)
	}
	if _, err := s.AppendItem(ctx, ana, note.ID, "x", caps, now); !errors.Is(err, ErrNotList) {
		t.Fatalf("append to a note: %v", err)
	}
	if _, err := s.Delete(ctx, ana, l.Entries[0].ID, now); err != nil {
		t.Fatalf("list author deleting an entry: %v", err)
	}
	// Deleting a list deletes its entries.
	if _, err := s.AppendItem(ctx, bo, list.ID, "eggs", caps, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Delete(ctx, principal.Owner, list.ID, now); err != nil {
		t.Fatal(err)
	}
	if hits, _ := s.Search(ctx, bo, "eggs", 0); len(hits) != 0 {
		t.Fatalf("entry outlived its list: %+v", hits)
	}
}

func TestCapsAndValidation(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	small := Caps{MaxItems: 2, MaxItemBytes: 10, MaxBytes: 15, MaxStoreBytes: 1 << 20}
	cases := []struct {
		in   NewItem
		want error
	}{
		{NewItem{Kind: "published", Title: "x"}, ErrKind},
		{NewItem{Kind: KindNote}, ErrEmpty},
		{NewItem{Kind: KindNote, Title: "bad\x00"}, ErrText},
		{NewItem{Kind: KindNote, Title: strings.Repeat("x", MaxTitleRunes+1)}, ErrTitleLong},
		{NewItem{Kind: KindNote, Title: "x", Audience: []string{"m_Bad"}}, ErrAudience},
		{NewItem{Kind: KindNote, Title: "x", Audience: []string{"system"}}, ErrAudience},
		{NewItem{Kind: KindNote, Title: "12345678901"}, ErrItemTooLarge},
	}
	for _, c := range cases {
		if _, err := s.Create(ctx, ana, c.in, small, now); !errors.Is(err, c.want) {
			t.Errorf("%+v: %v, want %v", c.in, err, c.want)
		}
	}
	if _, err := s.Create(ctx, ana, NewItem{Kind: KindNote, Title: "1234567890"}, small, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, ana, NewItem{Kind: KindNote, Title: "123456"}, small, now); !errors.Is(err, ErrAuthorFull) {
		t.Fatalf("author bytes: %v", err)
	}
	if _, err := s.Create(ctx, ana, NewItem{Kind: KindNote, Title: "1"}, small, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, ana, NewItem{Kind: KindNote, Title: "1"}, small, now); !errors.Is(err, ErrTooManyItems) {
		t.Fatalf("item count: %v", err)
	}
	// Bo's caps are his own; the store cap applies to everyone.
	tiny := Caps{MaxItems: 10, MaxItemBytes: 100, MaxBytes: 100, MaxStoreBytes: 15}
	if _, err := s.Create(ctx, bo, NewItem{Kind: KindNote, Title: "12345"}, tiny, now); !errors.Is(err, ErrStoreFull) {
		t.Fatalf("store cap: %v", err)
	}
	// Control characters are stripped; the author is never stored in the
	// audience; "all" wins.
	it, err := s.Create(ctx, bo, NewItem{Kind: KindNote, Title: "a\x1b[31mb", Body: "x\ry\u2028z", Audience: []string{"m_bo", "owner", "owner"}}, caps, now)
	if err != nil || it.Title != "a[31mb" || it.Body != "xyz" || strings.Join(it.Audience, ",") != "owner" {
		t.Fatalf("cleaned %+v %v", it, err)
	}
	if aud, all, err := NormalizeAudience("m_bo", []string{"m_ana", "ALL"}); err != nil || !all || aud != nil {
		t.Fatalf("all: %v %v %v", aud, all, err)
	}
}

func TestPurgePrincipal(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	anaList := mustCreate(t, s, ana, NewItem{Kind: KindList, Title: "ana list"})
	if _, err := s.AppendItem(ctx, bo, anaList.ID, "bo entry in ana list", caps, now); err != nil {
		t.Fatal(err)
	}
	boList := mustCreate(t, s, bo, NewItem{Kind: KindList, Title: "bo list", Audience: []string{"m_ana"}})
	if _, err := s.AppendItem(ctx, ana, boList.ID, "ana entry in bo list", caps, now); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMute(ctx, bo, ana, true, now); err != nil {
		t.Fatal(err)
	}
	if err := s.AddInbox(ctx, bo, ana, "hello", now); err != nil {
		t.Fatal(err)
	}
	r, err := s.PurgePrincipal(ctx, "m_ana")
	if err != nil {
		t.Fatal(err)
	}
	if r.Items != 3 || r.Mutes != 1 || r.Messages != 1 {
		t.Fatalf("purge %+v", r)
	}
	l, err := s.Get(ctx, bo, boList.ID)
	if err != nil || len(l.Entries) != 0 || len(l.Audience) != 0 {
		t.Fatalf("bo's list after purge %+v %v", l, err)
	}
	if _, err := s.Get(ctx, bo, anaList.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ana's list survived: %v", err)
	}
	if _, err := s.PurgePrincipal(ctx, "owner"); err == nil {
		t.Fatal("purged the owner")
	}
}

func TestMutesAndInbox(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	if m, _ := s.Muted(ctx, ana, bo); m {
		t.Fatal("muted by default")
	}
	_ = s.SetMute(ctx, ana, bo, true, now)
	_ = s.SetMute(ctx, ana, bo, true, now)
	if m, _ := s.Muted(ctx, ana, bo); !m {
		t.Fatal("not muted")
	}
	if l, _ := s.Mutes(ctx, ana); strings.Join(l, ",") != "m_bo" {
		t.Fatalf("mutes %v", l)
	}
	if m, _ := s.Muted(ctx, bo, ana); m {
		t.Fatal("mute is one way")
	}
	_ = s.SetMute(ctx, ana, bo, false, now)
	if m, _ := s.Muted(ctx, ana, bo); m {
		t.Fatal("still muted")
	}
	old := now.Add(-InboxMaxAge - time.Hour)
	_ = s.AddInbox(ctx, ana, bo, "old", old)
	for i := 0; i < InboxKeep+5; i++ {
		if err := s.AddInbox(ctx, ana, principal.Owner, "m", now.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Inbox(ctx, ana, 0, now.Add(time.Hour))
	if err != nil || len(got) != InboxKeep || got[0].From != "owner" {
		t.Fatalf("inbox %d %v", len(got), err)
	}
	for _, m := range got {
		if m.Text == "old" {
			t.Fatal("expired message kept")
		}
	}
	if got, _ := s.Inbox(ctx, bo, 0, now); len(got) != 0 {
		t.Fatalf("bo got ana's messages: %v", got)
	}
}

func TestPublished(t *testing.T) {
	members := filepath.Join(t.TempDir(), "members")
	dir := Dir(members)
	if text, err := ReadPublished(dir, 100); err != nil || text != "" {
		t.Fatalf("absent: %q %v", text, err)
	}
	if _, err := os.Stat(members); !os.IsNotExist(err) {
		t.Fatal("reading created the directory")
	}
	if _, err := WritePublished(dir, strings.Repeat("x", 101), 100); !errors.Is(err, ErrPublishedTooLarge) {
		t.Fatalf("too large: %v", err)
	}
	if n, err := WritePublished(dir, "Trash day is Monday.\x1b", 100); err != nil || n != 20 {
		t.Fatalf("write %d %v", n, err)
	}
	if text, _ := ReadPublished(dir, 100); text != "Trash day is Monday." {
		t.Fatalf("read %q", text)
	}
	if text, _ := ReadPublished(dir, 5); text != "Trash" {
		t.Fatalf("bounded read %q", text)
	}
	if _, err := WritePublished(dir, "", 100); err != nil {
		t.Fatal(err)
	}
	if text, _ := ReadPublished(dir, 100); text != "" {
		t.Fatalf("cleared %q", text)
	}
}

// Review L6: someone taken off a list's audience loses their entries on
// it; the list's author keeps theirs, the others in the audience keep
// theirs.
func TestAudienceChangeDropsRemovedEntries(t *testing.T) {
	s, _ := openTest(t)
	ctx := context.Background()
	list := mustCreate(t, s, ana, NewItem{Kind: KindList, Title: "chores", Audience: []string{"m_bo", "owner"}})
	for p, word := range map[principal.Principal]string{ana: "apple", bo: "banana", principal.Owner: "cherry"} {
		if _, err := s.AppendItem(ctx, p, list.ID, "entry "+word, caps, now); err != nil {
			t.Fatal(err)
		}
	}
	aud := []string{"owner"}
	l, err := s.Update(ctx, ana, list.ID, Update{Audience: &aud}, caps, now)
	if err != nil {
		t.Fatal(err)
	}
	var authors []string
	for _, e := range l.Entries {
		authors = append(authors, e.Author)
	}
	if joined := strings.Join(authors, ","); len(authors) != 2 || strings.Contains(joined, "m_bo") ||
		!strings.Contains(joined, "m_ana") || !strings.Contains(joined, "owner") {
		t.Fatalf("entries after removing bo: %v", authors)
	}
	if hits, _ := s.Search(ctx, principal.Owner, "banana", 0); len(hits) != 0 {
		t.Fatalf("bo's entry is still searchable: %+v", hits)
	}
}

// Review L5: after a purge nothing of the purged text is left in the
// index or in the database files.
func TestPurgeLeavesNoText(t *testing.T) {
	s, dir := openTest(t)
	ctx := context.Background()
	for i := 0; i < 10; i++ {
		mustCreate(t, s, ana, NewItem{Kind: KindNote, Title: "zebrapurgecanary", Body: strings.Repeat("zebrapurgecanary ", 10)})
	}
	mustCreate(t, s, bo, NewItem{Kind: KindNote, Title: "keep"})
	if _, err := s.PurgePrincipal(ctx, "m_ana"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM items_fts WHERE items_fts MATCH 'zebrapurgecanary'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("index still matches the purged text: %d %v", n, err)
	}
	for _, name := range []string{DBFile, DBFile + "-wal"} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "zebrapurgecanary") {
			t.Fatalf("%s still holds the purged text", name)
		}
	}
	if u, err := s.Usage(ctx); err != nil || len(u) != 1 || u[0].Author != "m_bo" || u[0].Items != 1 {
		t.Fatalf("usage after purge: %+v %v", u, err)
	}
}

// Review L2: the owner's relay requests are counted in shared.db.
func TestAdmitRelayOwner(t *testing.T) {
	s, dir := openTest(t)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if ok, err := s.AdmitRelay(ctx, "owner", 2, now); err != nil || !ok {
			t.Fatalf("relay %d: %v %v", i, ok, err)
		}
	}
	if ok, _ := s.AdmitRelay(ctx, "owner", 2, now); ok {
		t.Fatal("third relay within the hour admitted")
	}
	s.Close()
	s2, err := Open(dir, database.BuildDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if ok, _ := s2.AdmitRelay(ctx, "owner", 2, now); ok {
		t.Fatal("reopening forgot the count")
	}
	if ok, _ := s2.AdmitRelay(ctx, "owner", 2, now.Add(2*time.Hour)); !ok {
		t.Fatal("an hour later still refused")
	}
}

// Review M2: format characters (bidi overrides and isolates, zero-width,
// BOM) never survive in titles or bodies.
func TestCleanTextDropsFormatCharacters(t *testing.T) {
	s, _ := openTest(t)
	in := NewItem{Kind: KindNote, Title: "pay \u202eexe.txt", Body: "a\u2066b\u2069c\u200bd\ufeffe"}
	it, err := s.Create(context.Background(), ana, in, caps, now)
	if err != nil {
		t.Fatal(err)
	}
	if it.Title != "pay exe.txt" || it.Body != "abcde" {
		t.Fatalf("cleaned %q %q", it.Title, it.Body)
	}
}

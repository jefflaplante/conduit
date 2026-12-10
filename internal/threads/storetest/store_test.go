package storetest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"conduit/internal/database"
	"conduit/internal/sessions"
	"conduit/internal/threads"
)

func newStores(t *testing.T) (*sessions.Store, *threads.Store) {
	t.Helper()
	ss, err := sessions.NewStore(t.TempDir() + "/gateway.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	return ss, threads.NewStore(ss.DB())
}

func session(t *testing.T, ss *sessions.Store, user string) string {
	t.Helper()
	s, err := ss.GetOrCreateSession(user, fmt.Sprintf("tui_%s_%d", user, time.Now().UnixNano()))
	if err != nil {
		t.Fatal(err)
	}
	return s.Key
}

func TestStoredTimeLayoutMatchesDatabase(t *testing.T) {
	if threads.StoredTimeLayout != database.StoredTimeLayout {
		t.Fatalf("threads layout %q != database layout %q", threads.StoredTimeLayout, database.StoredTimeLayout)
	}
}

func TestCreateIdempotentLimitAndRev(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	if exists, _ := st.Any(ctx); exists {
		t.Fatal("rows in a fresh DB")
	}
	key := session(t, ss, "u1")
	th, rev, changed, err := st.Create(ctx, "owner", "t-alpha", "Thread 2", true, key)
	if err != nil || !changed || rev != 1 || th.SessionKey != key || !th.TitleAuto {
		t.Fatalf("create: %+v rev=%d changed=%v err=%v", th, rev, changed, err)
	}
	// A resent create changes nothing and keeps the revision.
	_, rev2, changed, err := st.Create(ctx, "owner", "t-alpha", "Other", false, session(t, ss, "u1"))
	if err != nil || changed || rev2 != 1 {
		t.Fatalf("resend: rev=%d changed=%v err=%v", rev2, changed, err)
	}
	for i := 1; i < threads.MaxOpen; i++ {
		if _, _, _, err := st.Create(ctx, "owner", fmt.Sprintf("t-%d", i), "x", true, session(t, ss, "u1")); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	if _, _, _, err := st.Create(ctx, "owner", "t-over", "x", true, session(t, ss, "u1")); !errors.Is(err, threads.ErrLimit) {
		t.Fatalf("past the cap: %v", err)
	}
	// The cap is per principal.
	if _, _, _, err := st.Create(ctx, "m_ana", "t-over", "x", true, session(t, ss, "principal:m_ana")); err != nil {
		t.Fatalf("member's own cap: %v", err)
	}
	// The revision survives reopening the database.
	rev, _ = st.Rev(ctx, "owner")
	again := threads.NewStore(ss.DB())
	if r, _ := again.Rev(ctx, "owner"); r != rev || r != int64(threads.MaxOpen) {
		t.Fatalf("rev after reopen = %d, want %d", r, rev)
	}
}

func TestPrincipalScoping(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	ownerKey, anaKey := session(t, ss, "u1"), session(t, ss, "principal:m_ana")
	if _, _, _, err := st.Create(ctx, "owner", "t-a", "Owner thread", false, ownerKey); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := st.Create(ctx, "m_ana", "t-b", "Ana thread", false, anaKey); err != nil {
		t.Fatal(err)
	}
	list, _, _ := st.Open(ctx, "owner")
	if len(list) != 1 || list[0].ID != "t-a" {
		t.Fatalf("owner sees %+v", list)
	}
	for _, c := range []struct{ p, id string }{{"owner", "t-b"}, {"m_ana", "t-a"}} {
		if _, err := st.Get(ctx, c.p, c.id); !errors.Is(err, threads.ErrNotFound) {
			t.Errorf("%s reads %s: %v", c.p, c.id, err)
		}
		if _, _, _, err := st.Rename(ctx, c.p, c.id, "x", false); !errors.Is(err, threads.ErrNotFound) {
			t.Errorf("%s renames %s: %v", c.p, c.id, err)
		}
		if _, _, _, err := st.Archive(ctx, c.p, c.id, threads.ArchivedByUser); !errors.Is(err, threads.ErrNotFound) {
			t.Errorf("%s archives %s: %v", c.p, c.id, err)
		}
	}
	// Adopting a session another principal holds is refused.
	res, _, err := st.Adopt(ctx, "owner", "t-steal", "x", false, anaKey, func() string { return "t-new" })
	if err != nil || !errors.Is(res.Err, threads.ErrConflict) {
		t.Fatalf("adopt of another principal's thread session: %+v %v", res, err)
	}
	// Adopting one's own known session maps to it (first title wins).
	res, _, err = st.Adopt(ctx, "owner", "t-local", "Other title", false, ownerKey, func() string { return "t-new" })
	if err != nil || res.Err != nil || res.Created || res.Thread.ID != "t-a" || res.Thread.Title != "Owner thread" {
		t.Fatalf("adopt known: %+v %v", res, err)
	}
	// An id in use for another session gets a fresh id.
	res, _, err = st.Adopt(ctx, "owner", "t-a", "Second", true, session(t, ss, "u1"), func() string { return "t-fresh" })
	if err != nil || res.Err != nil || !res.Created || res.Thread.ID != "t-fresh" {
		t.Fatalf("adopt with a taken id: %+v %v", res, err)
	}
	// Search is scoped to the principal's archived threads.
	if _, _, _, err := st.Archive(ctx, "m_ana", "t-b", threads.ArchivedByUser); err != nil {
		t.Fatal(err)
	}
	if hits, err := st.Search(ctx, "owner", "Ana", 10); err != nil || len(hits) != 0 {
		t.Fatalf("owner found the member's thread: %+v %v", hits, err)
	}
	if hits, err := st.Search(ctx, "m_ana", "Ana", 10); err != nil || len(hits) != 1 {
		t.Fatalf("member search: %+v %v", hits, err)
	}
}

func TestConcurrentCreatesAndAdoptsConverge(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := session(t, ss, "u1")
	var wg sync.WaitGroup
	ids := make([]string, 8)
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, _, err := st.Adopt(ctx, "owner", fmt.Sprintf("t-dev%d", i), "x", false, key, func() string { return fmt.Sprintf("t-gen%d", i) })
			if err == nil && res.Err == nil {
				ids[i] = res.Thread.ID
			}
		}(i)
	}
	wg.Wait()
	all, _ := st.All(ctx, "owner")
	if len(all) != 1 {
		t.Fatalf("%d threads for one session", len(all))
	}
	for i, id := range ids {
		if id != "" && id != all[0].ID {
			t.Errorf("device %d mapped to %s, not %s", i, id, all[0].ID)
		}
	}
}

func TestMainArchiveKeepReorder(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	home := session(t, ss, "u1")
	m, _, changed, err := st.EnsureMain(ctx, "owner", home, home)
	if err != nil || !changed || !m.Main || m.ID != threads.MainID {
		t.Fatalf("main: %+v %v", m, err)
	}
	if _, _, changed, _ := st.EnsureMain(ctx, "owner", home, home); changed {
		t.Fatal("main duplicated or rewritten")
	}
	if _, _, _, err := st.Archive(ctx, "owner", threads.MainID, threads.ArchivedByUser); !errors.Is(err, threads.ErrMain) {
		t.Fatalf("archive main: %v", err)
	}
	a, b := session(t, ss, "u1"), session(t, ss, "u1")
	st.Create(ctx, "owner", "t-a", "A", false, a)
	st.Create(ctx, "owner", "t-b", "B", false, b)
	// Main cannot move onto another thread's session.
	if _, _, _, err := st.EnsureMain(ctx, "owner", a, home); !errors.Is(err, threads.ErrConflict) {
		t.Fatalf("main onto a thread's session: %v", err)
	}
	order, _, changed, err := st.Reorder(ctx, "owner", []string{"t-b"})
	if err != nil || !changed || strings.Join(order, ",") != "main,t-b,t-a" {
		t.Fatalf("reorder: %v %v %v", order, changed, err)
	}
	if _, _, changed, _ := st.Reorder(ctx, "owner", []string{"t-b", "t-a"}); changed {
		t.Fatal("same order reported as a change")
	}
	if _, _, changed, err := st.Archive(ctx, "owner", "t-a", threads.ArchivedByUser); err != nil || !changed {
		t.Fatal(err)
	}
	if list, _, _ := st.Open(ctx, "owner"); len(list) != 2 {
		t.Fatalf("open after archive: %d", len(list))
	}
	th, _, changed, err := st.SetKeep(ctx, "owner", "t-a", true)
	if err != nil || !changed || !th.Keep {
		t.Fatalf("keep archived: %+v %v", th, err)
	}
	if _, _, _, err := st.SetKeep(ctx, "owner", threads.MainID, true); !errors.Is(err, threads.ErrMain) {
		t.Fatalf("keep main: %v", err)
	}
	th, _, _, err = st.Unarchive(ctx, "owner", "t-a")
	if err != nil || th.Archived() || th.Position != 2 {
		t.Fatalf("unarchive goes to the end: %+v %v", th, err)
	}
}

func TestUnarchivePastCap(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	st.Create(ctx, "owner", "t-old", "old", false, session(t, ss, "u1"))
	st.Archive(ctx, "owner", "t-old", threads.ArchivedByUser)
	for i := 0; i < threads.MaxOpen; i++ {
		if _, _, _, err := st.Create(ctx, "owner", fmt.Sprintf("t-%d", i), "x", true, session(t, ss, "u1")); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, _, err := st.Unarchive(ctx, "owner", "t-old"); !errors.Is(err, threads.ErrLimit) {
		t.Fatalf("unarchive past the cap: %v", err)
	}
}

func setArchivedAt(t *testing.T, db *sql.DB, principalID, id string, at time.Time) {
	t.Helper()
	if _, err := db.Exec(`UPDATE threads SET archived_at = ? WHERE principal = ? AND id = ?`,
		at.UTC().Format(threads.StoredTimeLayout), principalID, id); err != nil {
		t.Fatal(err)
	}
}

func TestRetentionPlan(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	now := time.Now()
	day := 24 * time.Hour
	for _, id := range []string{"t-89", "t-91", "t-kept"} {
		st.Create(ctx, "owner", id, id, false, session(t, ss, "u1"))
		st.Archive(ctx, "owner", id, threads.ArchivedByUser)
	}
	st.Create(ctx, "owner", "t-open", "open", false, session(t, ss, "u1"))
	setArchivedAt(t, ss.DB(), "owner", "t-89", now.Add(-89*day))
	setArchivedAt(t, ss.DB(), "owner", "t-91", now.Add(-91*day))
	setArchivedAt(t, ss.DB(), "owner", "t-kept", now.Add(-400*day))
	st.SetKeep(ctx, "owner", "t-kept", true)
	policy := threads.RetentionPolicy{DefaultDays: 90}
	days := func(p string, chosen *int) int { return policy.Effective(strings.HasPrefix(p, "m_"), chosen) }
	plan, err := st.RetentionPlan(ctx, now, days)
	if err != nil || len(plan) != 1 || plan[0].Thread.ID != "t-91" {
		t.Fatalf("plan at 90 days = %+v %v", plan, err)
	}
	// 0 = forever disables it.
	if err := st.SetRetentionChoice(ctx, "owner", 0); err != nil {
		t.Fatal(err)
	}
	if plan, _ := st.RetentionPlan(ctx, now, days); len(plan) != 0 {
		t.Fatalf("forever plan = %+v", plan)
	}
	// A shorter choice brings expiry forward, a longer one pushes it back.
	st.SetRetentionChoice(ctx, "owner", 30)
	if plan, _ := st.RetentionPlan(ctx, now, days); len(plan) != 2 {
		t.Fatalf("30-day plan = %d", len(plan))
	}
	st.SetRetentionChoice(ctx, "owner", 365)
	if plan, _ := st.RetentionPlan(ctx, now, days); len(plan) != 0 {
		t.Fatalf("365-day plan = %d", len(plan))
	}
	// The plan deletes nothing.
	if all, _ := st.All(ctx, "owner"); len(all) != 4 {
		t.Fatalf("rows after planning: %d", len(all))
	}
}

func addRaw(t *testing.T, db *sql.DB, key, id, role, content, ts, md string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO messages (id, session_key, role, content, timestamp, metadata) VALUES (?, ?, ?, ?, ?, ?)`,
		id, key, role, content, ts, md); err != nil {
		t.Fatal(err)
	}
}

func ids(msgs []threads.Message) string {
	var out []string
	for _, m := range msgs {
		out = append(out, m.ID)
	}
	return strings.Join(out, ",")
}

func TestPaging(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := session(t, ss, "u1")
	db := ss.DB()
	same := "2026-01-01 10:00:00.000000000"
	addRaw(t, db, key, "m1", "user", "one", "2026-01-01 09:00:00.000000000", "")
	addRaw(t, db, key, "m2", "assistant", "two", same, "")
	addRaw(t, db, key, "m3", "tool", "tool output", same, "")
	addRaw(t, db, key, "m4", "user", "four", same, `{"media_ids":"abc"}`)
	addRaw(t, db, key, "m5", "assistant", "five", "2026-01-01 11:00:00.000000000", "")
	addRaw(t, db, key, "m0", "assistant", "[Context Summary]", "2026-01-01 08:00:00.000000000", `{"compaction_summary":"true"}`)

	p, err := st.Page(ctx, key, threads.PageRequest{Limit: 2})
	if err != nil || ids(p.Messages) != "m4,m5" || !p.More || p.AfterCursor != "m0" {
		t.Fatalf("newest = %s more=%v after=%q err=%v", ids(p.Messages), p.More, p.AfterCursor, err)
	}
	if len(p.Messages[0].Media) != 1 || p.Messages[0].Media[0] != "abc" {
		t.Errorf("media = %v", p.Messages[0].Media)
	}
	p, _ = st.Page(ctx, key, threads.PageRequest{Before: "m4", Limit: 2})
	if ids(p.Messages) != "m1,m2" || !p.More {
		t.Fatalf("before m4 = %s more=%v (equal timestamps break by rowid; tool rows left out)", ids(p.Messages), p.More)
	}
	p, _ = st.Page(ctx, key, threads.PageRequest{Before: "m1", Limit: 5})
	if ids(p.Messages) != "m0" || p.More || p.Messages[0].Kind != threads.KindSummary {
		t.Fatalf("before m1 = %s more=%v", ids(p.Messages), p.More)
	}
	// After walks insertion order: m0 was inserted last (with the oldest
	// timestamp), so it comes after m5 and is shown first.
	p, _ = st.Page(ctx, key, threads.PageRequest{After: "m2", Limit: 5})
	if ids(p.Messages) != "m0,m4,m5" || p.More || p.AfterCursor != "m0" {
		t.Fatalf("after m2 = %s more=%v after=%q", ids(p.Messages), p.More, p.AfterCursor)
	}
	if _, err := st.Page(ctx, key, threads.PageRequest{After: "gone"}); !errors.Is(err, threads.ErrAnchorGone) {
		t.Fatalf("missing anchor: %v", err)
	}
	// An anchor from another session is gone too.
	if _, err := st.Page(ctx, session(t, ss, "u1"), threads.PageRequest{Before: "m4"}); !errors.Is(err, threads.ErrAnchorGone) {
		t.Fatalf("anchor of another session: %v", err)
	}
	if _, err := st.Message(ctx, key, "m3", 0, 0); !errors.Is(err, threads.ErrNotFound) {
		t.Fatalf("tool row fetched: %v", err)
	}
}

func TestPagingByteBudgetAndVacuum(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := session(t, ss, "u1")
	db := ss.DB()
	big := strings.Repeat("y", 2<<20)
	addRaw(t, db, key, "a1", "user", "first", "2026-01-01 09:00:00.000000000", "")
	addRaw(t, db, key, "a2", "assistant", big, "2026-01-01 09:00:01.000000000", "")
	addRaw(t, db, key, "a3", "user", "third", "2026-01-01 09:00:02.000000000", "")
	// max_bytes below 8 KiB counts as 8 KiB; every message is then cut so
	// that even a lone one fits.
	p, err := st.Page(ctx, key, threads.PageRequest{Limit: 10, MaxBytes: 1024})
	if err != nil || ids(p.Messages) != "a1,a2,a3" || p.More || !p.Messages[1].Truncated {
		t.Fatalf("budget page = %s more=%v err=%v", ids(p.Messages), p.More, err)
	}
	total := 0
	for _, m := range p.Messages {
		total += threads.EncodedSize(m)
	}
	if total > 2*threads.FrameReserve-threads.FrameReserve {
		t.Fatalf("page of %d encoded bytes over the 8 KiB budget", total)
	}
	p, _ = st.Page(ctx, key, threads.PageRequest{Before: "a3", Limit: 10})
	msgs := p.Messages
	if len(msgs) == 0 || msgs[len(msgs)-1].ID != "a2" || !msgs[len(msgs)-1].Truncated || msgs[len(msgs)-1].Length != len(big) {
		t.Fatalf("big message not truncated: %d messages", len(msgs))
	}
	// Ranged reads join up to the whole message, each under 1 MiB encoded.
	var whole strings.Builder
	for off := 0; ; {
		part, err := st.Message(ctx, key, "a2", off, 0)
		if err != nil || part.Offset != off || threads.JSONStringLen(part.Content) > threads.MaxGetBytes {
			t.Fatalf("range at %d: offset %d, %d bytes, %v", off, part.Offset, len(part.Content), err)
		}
		whole.WriteString(part.Content)
		off += len(part.Content)
		if !part.Truncated {
			break
		}
	}
	if whole.String() != big {
		t.Fatalf("ranges joined to %d of %d bytes", whole.Len(), len(big))
	}
	if _, err := db.Exec(`VACUUM`); err != nil {
		t.Fatal(err)
	}
	p, err = st.Page(ctx, key, threads.PageRequest{After: "a1", Limit: 1})
	if err != nil || ids(p.Messages) != "a2" {
		t.Fatalf("after VACUUM = %s %v", ids(p.Messages), err)
	}
}

func TestEpochHookAndDelete(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := session(t, ss, "u1")
	var mu sync.Mutex
	var reset []string
	ss.SetTranscriptResetHook(func(k string) { mu.Lock(); reset = append(reset, k); mu.Unlock() })
	st.Create(ctx, "owner", "t-a", "A", false, key)
	if _, err := ss.AddMessage(key, "user", "hello", nil); err != nil {
		t.Fatal(err)
	}
	if err := ss.ClearSessionMessages(key); err != nil {
		t.Fatal(err)
	}
	if len(reset) != 1 || reset[0] != key {
		t.Fatalf("reset hook calls = %v", reset)
	}
	th, rev, found, err := st.BumpEpoch(ctx, key)
	if err != nil || !found || th.Epoch != 1 || rev < 2 {
		t.Fatalf("epoch: %+v rev=%d %v", th, rev, err)
	}
	m1, _ := ss.AddMessage(key, "user", "a", nil)
	ss.AddMessage(key, "assistant", "b", nil)
	if _, err := ss.ApplyCompaction(key, []string{m1.ID}, sessions.CompactionSummary{Role: "assistant", Content: "sum"}); err != nil {
		t.Fatal(err)
	}
	if len(reset) != 2 {
		t.Fatalf("compaction did not call the hook: %v", reset)
	}

	if _, err := db(ss).Exec(`INSERT INTO surface_sessions (session_key, snapshot, updated_at) VALUES (?, '{}', '')`, key); err != nil {
		t.Fatal(err)
	}
	st.Archive(ctx, "owner", "t-a", threads.ArchivedByUser)
	tables, _ := sessions.DetectDependentTables(ctx, ss.DB())
	gone, _, _, err := st.Delete(ctx, "owner", "t-a", func(ctx context.Context, tx *sql.Tx, k string) error {
		return sessions.DeleteSessionWithSurfaceTx(ctx, tx, k, tables)
	}, nil)
	if err != nil || gone.SessionKey != key {
		t.Fatalf("delete: %+v %v", gone, err)
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM threads`, `SELECT COUNT(*) FROM sessions WHERE key = ?`,
		`SELECT COUNT(*) FROM messages WHERE session_key = ?`, `SELECT COUNT(*) FROM surface_sessions WHERE session_key = ?`,
	} {
		var n int
		args := []any{}
		if strings.Contains(q, "?") {
			args = append(args, key)
		}
		if err := ss.DB().QueryRow(q, args...).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s = %d %v", q, n, err)
		}
	}
	if _, _, _, err := st.Delete(ctx, "owner", threads.MainID, nil, nil); !errors.Is(err, threads.ErrNotFound) && !errors.Is(err, threads.ErrMain) {
		t.Fatalf("delete main: %v", err)
	}
}

func db(ss *sessions.Store) *sql.DB { return ss.DB() }

func TestOrphansAndMemberPurge(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	anaKey, err := ss.GetOrCreatePrincipalSession("principal:m_ana", "tui_principal:m_ana", "m_ana", false)
	if err != nil {
		t.Fatal(err)
	}
	st.Create(ctx, "m_ana", "t-ana", "Ana", false, anaKey.Key)
	ownerKey := session(t, ss, "u1")
	st.Create(ctx, "owner", "t-own", "Own", false, ownerKey)
	if _, err := ss.DB().Exec(`DELETE FROM sessions WHERE key = ?`, ownerKey); err != nil {
		t.Fatal(err)
	}
	orph, err := st.Orphans(ctx)
	if err != nil || len(orph) != 1 || orph[0].ID != "t-own" {
		t.Fatalf("orphans = %+v %v", orph, err)
	}
	res, err := sessions.PurgePrincipalSessions(ctx, ss.DB(), "m_ana")
	if err != nil || res.Threads != 1 {
		t.Fatalf("purge = %+v %v", res, err)
	}
	if _, err := st.Get(ctx, "m_ana", "t-ana"); !errors.Is(err, threads.ErrNotFound) {
		t.Fatalf("member thread after purge: %v", err)
	}
	if _, err := st.Get(ctx, "owner", "t-own"); err != nil {
		t.Fatalf("owner thread touched by the member purge: %v", err)
	}
}

func TestArchivedPagingAndSearchSnippet(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	base := time.Now().Add(-time.Hour)
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("t-%d", i)
		key := session(t, ss, "u1")
		st.Create(ctx, "owner", id, "Thread "+id, false, key)
		st.Archive(ctx, "owner", id, threads.ArchivedByUser)
		setArchivedAt(t, ss.DB(), "owner", id, base.Add(time.Duration(i)*time.Minute))
		if i == 2 {
			ss.AddMessage(key, "user", strings.Repeat("filler ", 60)+"Job A ran twice "+strings.Repeat("tail ", 60), nil)
		}
	}
	page, next, err := st.Archived(ctx, "owner", "", 2)
	if err != nil || len(page) != 2 || page[0].ID != "t-4" || next == "" {
		t.Fatalf("first page: %v next=%q %v", page, next, err)
	}
	var seen []string
	for cursor := ""; ; {
		p, n, err := st.Archived(ctx, "owner", cursor, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, th := range p {
			seen = append(seen, th.ID)
		}
		if n == "" {
			break
		}
		cursor = n
	}
	if strings.Join(seen, ",") != "t-4,t-3,t-2,t-1,t-0" {
		t.Fatalf("paged = %v", seen)
	}
	hits, err := st.Search(ctx, "owner", "ran twice", 10)
	if err != nil || len(hits) != 1 || hits[0].Thread.ID != "t-2" || hits[0].Message == "" {
		t.Fatalf("search = %+v %v", hits, err)
	}
	if n := len([]rune(hits[0].Snippet)); n > threads.SnippetRunes || !strings.Contains(hits[0].Snippet, "ran twice") {
		t.Fatalf("snippet %q (%d runes)", hits[0].Snippet, n)
	}
	// FTS syntax is matched as text.
	if _, err := st.Search(ctx, "owner", `"unbalanced OR (`, 10); err != nil {
		t.Fatalf("hostile query: %v", err)
	}
}

// A message written after the client's anchor with an EARLIER timestamp
// (writers outside the turn lock take their timestamp before the write
// lock) is still returned by "after".
func TestAfterCatchUpSeesLateRowsWithOldTimestamps(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := session(t, ss, "u1")
	db := ss.DB()
	addRaw(t, db, key, "x1", "user", "one", "2026-01-01 10:00:00.000000000", "")
	addRaw(t, db, key, "x2", "assistant", "two", "2026-01-01 10:00:05.000000000", "")
	p, _ := st.Page(ctx, key, threads.PageRequest{})
	if p.AfterCursor != "x2" {
		t.Fatalf("after cursor = %q", p.AfterCursor)
	}
	addRaw(t, db, key, "x3", "user", "late delivery", "2026-01-01 10:00:01.000000000", "")
	p, err := st.Page(ctx, key, threads.PageRequest{After: "x2"})
	if err != nil || ids(p.Messages) != "x3" || p.AfterCursor != "x3" {
		t.Fatalf("catch-up = %s after=%q %v", ids(p.Messages), p.AfterCursor, err)
	}
}

// The page queries use the indexes and never sort in a temp B-tree.
func TestPageQueryPlans(t *testing.T) {
	ss, _ := newStores(t)
	for q, args := range threads.PageQueries() {
		rows, err := ss.DB().Query(`EXPLAIN QUERY PLAN `+q, args...)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		rows.Close()
		joined := strings.Join(plan, " | ")
		if !strings.Contains(joined, "idx_messages_session_") {
			t.Errorf("no index in plan %q for %s", joined, q)
		}
		if strings.Contains(joined, "TEMP B-TREE") {
			t.Errorf("temp B-tree in plan %q for %s", joined, q)
		}
	}
}

func TestCreateOrAdoptArchived(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := session(t, ss, "u1")
	st.Create(ctx, "owner", "t-a", "A", false, key)
	st.Archive(ctx, "owner", "t-a", threads.ArchivedByUser)
	if _, _, _, err := st.Create(ctx, "owner", "t-a", "A", false, session(t, ss, "u1")); !errors.Is(err, threads.ErrArchived) {
		t.Fatalf("create of an archived id: %v", err)
	}
	res, _, err := st.Adopt(ctx, "owner", "t-other", "A", false, key, func() string { return "t-x" })
	if err != nil || !errors.Is(res.Err, threads.ErrArchived) {
		t.Fatalf("adopt of an archived session: %+v %v", res, err)
	}
}

// Main is the most recently active home session with messages, whichever
// device asks; the other homes with messages become threads; a second call
// changes nothing.
func TestHomeSessionsAndCreateMain(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	mk := func(user string, msgs int) string {
		s, err := ss.GetOrCreateSession(user, "tui_"+user)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ss.StampSessionPrincipal(s.Key, "owner"); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < msgs; i++ {
			if _, err := ss.AddMessage(s.Key, "user", "hi", nil); err != nil {
				t.Fatal(err)
			}
		}
		return s.Key
	}
	mac := mk("aegis-mac", 2)
	time.Sleep(5 * time.Millisecond)
	ios := mk("aegis-ios", 1) // most recent
	empty := mk("aegis-watch", 0)
	other, _ := ss.GetOrCreateSession("aegis-mac", "tui_aegis-mac_123") // a create session: never a home
	ss.AddMessage(other.Key, "user", "x", nil)
	telegram, _ := ss.GetOrCreateSession("42", "telegram")
	ss.AddMessage(telegram.Key, "user", "x", nil)
	for _, who := range []string{"aegis-mac", "aegis-watch"} {
		homes, err := st.HomeSessions(ctx, "owner", who)
		if err != nil {
			t.Fatal(err)
		}
		if len(homes) != 3 || homes[0].SessionKey != ios || homes[1].SessionKey != mac || homes[2].SessionKey != empty {
			t.Fatalf("homes for %s = %+v", who, homes)
		}
	}
	main, _, created, err := st.CreateMain(ctx, "owner", ios, ios, []threads.HomeThread{{SessionKey: mac, Title: "Main (aegis-mac)"}})
	if err != nil || !created || main.SessionKey != ios {
		t.Fatalf("create main: %+v %v", main, err)
	}
	if _, _, created, _ := st.CreateMain(ctx, "owner", mac, mac, nil); created {
		t.Fatal("Main chosen twice")
	}
	th, err := st.BySession(ctx, mac)
	if err != nil || th.ID != threads.HomeThreadID(mac) || th.Title != "Main (aegis-mac)" || th.TitleAuto || th.Archived() {
		t.Fatalf("former home thread: %+v %v", th, err)
	}
	idx, _ := st.Index(ctx)
	if !idx[ios].Main || idx[mac].ID != th.ID {
		t.Fatalf("index = %+v", idx)
	}
}

// Search returns up to limit DISTINCT threads even when one thread has
// many matching messages.
func TestSearchDistinctThreads(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	for i := 0; i < 4; i++ {
		id := fmt.Sprintf("t-%d", i)
		key := session(t, ss, "u1")
		st.Create(ctx, "owner", id, "x", false, key)
		n := 1
		if i == 0 {
			n = 30
		}
		for j := 0; j < n; j++ {
			ss.AddMessage(key, "user", "needle here", nil)
		}
		st.Archive(ctx, "owner", id, threads.ArchivedByUser)
	}
	hits, err := st.Search(ctx, "owner", "needle", 3)
	if err != nil || len(hits) != 3 {
		t.Fatalf("hits = %d %v", len(hits), err)
	}
	seen := map[string]bool{}
	for _, h := range hits {
		if seen[h.Thread.ID] {
			t.Fatalf("thread %s twice", h.Thread.ID)
		}
		seen[h.Thread.ID] = true
	}
}

func TestPositionsContiguous(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	for _, id := range []string{"t-a", "t-b", "t-c"} {
		st.Create(ctx, "owner", id, id, false, session(t, ss, "u1"))
	}
	st.Archive(ctx, "owner", "t-a", threads.ArchivedByUser)
	list, _, _ := st.Open(ctx, "owner")
	for i, th := range list {
		if th.Position != i+1 {
			t.Fatalf("positions after archive: %s at %d", th.ID, th.Position)
		}
	}
	th, _, _, _ := st.Unarchive(ctx, "owner", "t-a")
	if th.Position != 3 {
		t.Fatalf("unarchived at %d", th.Position)
	}
}

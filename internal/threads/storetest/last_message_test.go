package storetest

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"conduit/internal/sessions"
	"conduit/internal/threads"
)

// lastOf reads the thread three ways (one thread, by session, in the open
// list) and checks that they name the same last message, and that it is
// the after cursor of a newest history page read at the same moment.
func lastOf(t *testing.T, st *threads.Store, principalID, id string) threads.Thread {
	t.Helper()
	ctx := context.Background()
	th, err := st.Get(ctx, principalID, id)
	if err != nil {
		t.Fatal(err)
	}
	by, err := st.BySession(ctx, th.SessionKey)
	if err != nil || by.LastMessageID != th.LastMessageID || by.MessageCount != th.MessageCount {
		t.Fatalf("by session: last=%q count=%d, by id: last=%q count=%d (%v)",
			by.LastMessageID, by.MessageCount, th.LastMessageID, th.MessageCount, err)
	}
	if !th.Archived() {
		list, _, err := st.Open(ctx, principalID)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, o := range list {
			if o.ID == id {
				found = true
				if o.LastMessageID != th.LastMessageID {
					t.Fatalf("open list last=%q, thread last=%q", o.LastMessageID, th.LastMessageID)
				}
			}
		}
		if !found {
			t.Fatalf("%s is not in the open list", id)
		}
	}
	page, err := st.Page(ctx, th.SessionKey, threads.PageRequest{})
	if err != nil || page.AfterCursor != th.LastMessageID {
		t.Fatalf("after cursor %q != last message %q (%v)", page.AfterCursor, th.LastMessageID, err)
	}
	return th
}

// The last message is the last INSERTED user or assistant row: tool and
// system rows after it are passed over, and a row inserted later with an
// older timestamp still counts as the last.
func TestLastMessageID(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := session(t, ss, "u1")
	if _, _, _, err := st.Create(ctx, "owner", "t-a", "A", false, key); err != nil {
		t.Fatal(err)
	}
	if th := lastOf(t, st, "owner", "t-a"); th.LastMessageID != "" || th.MessageCount != 0 {
		t.Fatalf("empty thread: last=%q count=%d", th.LastMessageID, th.MessageCount)
	}
	u, _ := ss.AddMessage(key, "user", "hello", nil)
	if th := lastOf(t, st, "owner", "t-a"); th.LastMessageID != u.ID || th.MessageCount != 1 {
		t.Fatalf("after the user line: last=%q count=%d", th.LastMessageID, th.MessageCount)
	}
	a, _ := ss.AddMessage(key, "assistant", "hi", nil)
	if th := lastOf(t, st, "owner", "t-a"); th.LastMessageID != a.ID || th.MessageCount != 2 {
		t.Fatalf("after the reply: last=%q count=%d", th.LastMessageID, th.MessageCount)
	}
	// Tool and system rows never reach clients: the count moves, the last
	// message does not.
	if _, err := ss.AddMessage(key, "tool", "{}", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ss.AddMessage(key, "system", "note", nil); err != nil {
		t.Fatal(err)
	}
	if th := lastOf(t, st, "owner", "t-a"); th.LastMessageID != a.ID || th.MessageCount != 4 {
		t.Fatalf("after tool and system rows: last=%q count=%d", th.LastMessageID, th.MessageCount)
	}
	// Inserted last, stamped first: insertion order decides.
	addRaw(t, ss.DB(), key, "late-old", "assistant", "late", "2001-01-01 00:00:00.000000000", "{}")
	if th := lastOf(t, st, "owner", "t-a"); th.LastMessageID != "late-old" {
		t.Fatalf("a late row with an old timestamp: last=%q", th.LastMessageID)
	}
	// Only tool and system rows: no last message.
	only := session(t, ss, "u1")
	st.Create(ctx, "owner", "t-tools", "T", false, only)
	ss.AddMessage(only, "tool", "{}", nil)
	ss.AddMessage(only, "system", "x", nil)
	if th := lastOf(t, st, "owner", "t-tools"); th.LastMessageID != "" || th.MessageCount != 2 {
		t.Fatalf("tool-only thread: last=%q count=%d", th.LastMessageID, th.MessageCount)
	}
}

// A reset leaves no last message; a compaction makes the summary (the last
// inserted row) the last message; both move the epoch through the hook.
func TestLastMessageIDResetAndCompaction(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := session(t, ss, "u1")
	st.Create(ctx, "owner", "t-a", "A", false, key)
	ss.SetTranscriptResetHook(func(k string) {
		if _, _, _, err := st.BumpEpoch(ctx, k); err != nil {
			t.Errorf("epoch: %v", err)
		}
	})
	m1, _ := ss.AddMessage(key, "user", "a", nil)
	m2, _ := ss.AddMessage(key, "assistant", "b", nil)
	m3, _ := ss.AddMessage(key, "user", "c", nil)
	before := lastOf(t, st, "owner", "t-a")
	if before.LastMessageID != m3.ID || before.Epoch != 0 {
		t.Fatalf("before: %+v", before)
	}
	sum, err := ss.ApplyCompaction(key, []string{m1.ID, m2.ID}, sessions.CompactionSummary{Role: "assistant", Content: "sum"})
	if err != nil {
		t.Fatal(err)
	}
	after := lastOf(t, st, "owner", "t-a")
	if after.LastMessageID != sum.ID || after.Epoch != 1 || after.MessageCount != 2 {
		t.Fatalf("after compaction: last=%q (summary %q, kept %q) epoch=%d count=%d",
			after.LastMessageID, sum.ID, m3.ID, after.Epoch, after.MessageCount)
	}
	// Compacting everything that was the tail: the old id is gone.
	if _, err := ss.ApplyCompaction(key, []string{m3.ID}, sessions.CompactionSummary{Content: "sum2"}); err != nil {
		t.Fatal(err)
	}
	if th := lastOf(t, st, "owner", "t-a"); th.LastMessageID == m3.ID || th.LastMessageID == "" || th.Epoch != 2 {
		t.Fatalf("after compacting the tail: %+v", th)
	}
	if err := ss.ClearSessionMessages(key); err != nil {
		t.Fatal(err)
	}
	if th := lastOf(t, st, "owner", "t-a"); th.LastMessageID != "" || th.MessageCount != 0 || th.Epoch != 3 {
		t.Fatalf("after reset: last=%q count=%d epoch=%d", th.LastMessageID, th.MessageCount, th.Epoch)
	}
	n, _ := ss.AddMessage(key, "user", "again", nil)
	if th := lastOf(t, st, "owner", "t-a"); th.LastMessageID != n.ID || th.Epoch != 3 {
		t.Fatalf("after the reset's first message: %+v", th)
	}
}

// Each principal's threads name only messages of their own sessions; an
// archived thread keeps its last message, in the archived list too.
func TestLastMessageIDMemberAndArchived(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	ownerKey, anaKey := session(t, ss, "u1"), session(t, ss, "principal:m_ana")
	st.Create(ctx, "owner", "t-a", "Owner thread", false, ownerKey)
	st.Create(ctx, "m_ana", "t-a", "Ana thread", false, anaKey) // the same id, another principal
	o, _ := ss.AddMessage(ownerKey, "assistant", "owner's", nil)
	a, _ := ss.AddMessage(anaKey, "assistant", "ana's", nil)
	if th := lastOf(t, st, "owner", "t-a"); th.LastMessageID != o.ID {
		t.Fatalf("owner: last=%q want %q", th.LastMessageID, o.ID)
	}
	if th := lastOf(t, st, "m_ana", "t-a"); th.LastMessageID != a.ID {
		t.Fatalf("member: last=%q want %q", th.LastMessageID, a.ID)
	}
	for _, p := range []string{"owner", "m_ana"} {
		list, _, _ := st.Open(ctx, p)
		for _, th := range list {
			var n int
			if err := ss.DB().QueryRow(`SELECT COUNT(*) FROM messages WHERE id = ? AND session_key = ?`,
				th.LastMessageID, th.SessionKey).Scan(&n); err != nil || n != 1 {
				t.Errorf("%s/%s names %q, which is not a message of its session", p, th.ID, th.LastMessageID)
			}
		}
	}
	if _, _, _, err := st.Archive(ctx, "m_ana", "t-a", threads.ArchivedByUser); err != nil {
		t.Fatal(err)
	}
	if th := lastOf(t, st, "m_ana", "t-a"); !th.Archived() || th.LastMessageID != a.ID {
		t.Fatalf("archived: %+v", th)
	}
	arch, _, err := st.Archived(ctx, "m_ana", "", 10)
	if err != nil || len(arch) != 1 || arch[0].LastMessageID != a.ID {
		t.Fatalf("archived list: %+v %v", arch, err)
	}
	if th := lastOf(t, st, "owner", "t-a"); th.LastMessageID != o.ID {
		t.Fatalf("owner after the member's archive: last=%q", th.LastMessageID)
	}
}

// The thread reads find the last message through the session's index
// entries, newest first: no scan of messages, and no sort of them.
func TestListQueryPlans(t *testing.T) {
	ss, st := newStores(t)
	ctx := context.Background()
	// Enough rows that a scan would be the planner's honest choice if the
	// statement allowed it.
	for i := 0; i < 3; i++ {
		key := session(t, ss, fmt.Sprintf("u%d", i))
		st.Create(ctx, "owner", fmt.Sprintf("t-%d", i), "T", false, key)
		for j := 0; j < 40; j++ {
			ss.AddMessage(key, "user", "x", nil)
		}
	}
	if _, err := ss.DB().Exec(`ANALYZE`); err != nil {
		t.Fatal(err)
	}
	for q, args := range threads.ListQueries() {
		rows, err := ss.DB().Query(`EXPLAIN QUERY PLAN `+q, args...)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		var plan []string
		sub := -1 // the plan node of the last-message subquery
		sorted := false
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
			if strings.Contains(detail, "SCALAR SUBQUERY") {
				sub = id
			}
			// The open list sorts its few thread rows (a node of the
			// outer statement); nothing may sort messages.
			if parent == sub && sub >= 0 && strings.Contains(detail, "TEMP B-TREE") {
				sorted = true
			}
		}
		rows.Close()
		joined := strings.Join(plan, " | ")
		if !strings.Contains(joined, "SEARCH lm USING INDEX idx_messages_session_key (session_key=?)") {
			t.Errorf("the last message is not found by the session index in plan %q for %s", joined, q)
		}
		if strings.Contains(joined, "SCAN lm") || strings.Contains(joined, "SCAN s") {
			t.Errorf("scan in plan %q for %s", joined, q)
		}
		if sub < 0 || sorted {
			t.Errorf("messages sorted, or no subquery node, in plan %q for %s", joined, q)
		}
	}
}

// Tool and system rows written after the last user or assistant message
// are passed over one by one, on a long session too.
func TestLastMessagePassesOverTrailingRows(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := session(t, ss, "u1")
	st.Create(ctx, "owner", "t-a", "A", false, key)
	tx, err := ss.DB().Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5000; i++ {
		if _, err := tx.Exec(`INSERT INTO messages (id, session_key, role, content, timestamp, metadata) VALUES (?, ?, ?, 'x', ?, '{}')`,
			fmt.Sprintf("m%05d", i), key, []string{"user", "assistant"}[i%2], fmt.Sprintf("2026-01-01 00:00:00.%09d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if th := lastOf(t, st, "owner", "t-a"); th.LastMessageID != "m04999" {
		t.Fatalf("last=%q", th.LastMessageID)
	}
	for i := 0; i < 30; i++ {
		addRaw(t, ss.DB(), key, fmt.Sprintf("tool%02d", i), "tool", "{}", "2026-01-02 00:00:00.000000000", "{}")
	}
	if th := lastOf(t, st, "owner", "t-a"); th.LastMessageID != "m04999" {
		t.Fatalf("after trailing tool rows: last=%q", th.LastMessageID)
	}
}

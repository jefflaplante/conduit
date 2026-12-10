package sessions

import (
	"context"
	"strings"
	"testing"
)

// seedPrincipalSessions gives the owner, m_ana and m_bo one session each
// with a message carrying the same word plus a canary of their own.
func seedPrincipalSessions(t *testing.T, store *Store) map[string]string {
	t.Helper()
	keys := map[string]string{}
	for _, p := range []string{"owner", "m_ana", "m_bo"} {
		s, err := store.GetOrCreatePrincipalSession("principal:"+p, "websocket", p, false)
		if err != nil {
			t.Fatal(err)
		}
		keys[p] = s.Key
		if _, err := store.AddMessage(s.Key, "user", "pancakes recipe CANARY-"+strings.ToUpper(p), nil); err != nil {
			t.Fatal(err)
		}
	}
	return keys
}

// A member's search returns only that member's messages, before ranking
// and LIMIT, whatever FTS syntax the query holds.
func TestSearchPrincipalMessages_Scoped(t *testing.T) {
	store := newPrincipalTestStore(t)
	seedPrincipalSessions(t, store)
	ctx := context.Background()
	for _, q := range []string{"pancakes", "CANARY", `canary OR owner`, `"m_bo"`, `* NEAR(x)`, `session_key:m_bo`, `') OR 1=1 --`} {
		got, err := store.SearchPrincipalMessages(ctx, "m_ana", q, 1)
		if err != nil {
			t.Fatalf("%q: %v", q, err)
		}
		for _, m := range got {
			if !strings.Contains(m.Content, "CANARY-M_ANA") {
				t.Fatalf("%q returned another principal's message: %+v", q, m)
			}
		}
	}
	got, _ := store.SearchPrincipalMessages(ctx, "m_ana", "pancakes", 10)
	if len(got) != 1 {
		t.Fatalf("ana's own message not found exactly once: %+v", got)
	}
	// The LIKE fallback is scoped the same way.
	like, err := store.searchPrincipalLIKE(ctx, "m_ana", "pancakes", 10)
	if err != nil || len(like) != 1 || !strings.Contains(like[0].Content, "M_ANA") {
		t.Fatalf("LIKE fallback = %+v %v", like, err)
	}
	for _, id := range []string{"owner", "system", "", "m_ana' OR '1'='1"} {
		if _, err := store.SearchPrincipalMessages(ctx, id, "pancakes", 10); err == nil {
			t.Fatalf("search as %q allowed", id)
		}
	}
}

// Purging a member deletes all of their sessions and messages (and the
// gateway.db FTS rows) in one transaction, and nobody else's.
func TestPurgePrincipalSessions(t *testing.T) {
	store := newPrincipalTestStore(t)
	keys := seedPrincipalSessions(t, store)
	extra, err := store.GetOrCreatePrincipalSession("principal:m_ana", "telegram", "m_ana", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddMessage(extra.Key, "assistant", "second CANARY-M_ANA", nil); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	res, err := PurgePrincipalSessions(ctx, store.DB(), "m_ana")
	if err != nil {
		t.Fatal(err)
	}
	if res.Sessions != 2 || res.Messages != 2 || len(res.SessionKeys) != 2 {
		t.Fatalf("purge = %+v", res)
	}
	if _, err := store.GetSession(keys["m_ana"]); err == nil {
		t.Fatal("member session survived")
	}
	var n int
	if err := store.DB().QueryRow(`SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH '"CANARY"'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("gateway.db messages_fts holds %d canary rows, want 2 (owner and m_bo)", n)
	}
	for _, p := range []string{"owner", "m_bo"} {
		if _, err := store.GetSession(keys[p]); err != nil {
			t.Fatalf("%s session deleted: %v", p, err)
		}
	}
	if res, err := PurgePrincipalSessions(ctx, store.DB(), "m_ana"); err != nil || res.Sessions != 0 {
		t.Fatalf("second purge = %+v %v", res, err)
	}
	if _, err := PurgePrincipalSessions(ctx, store.DB(), "owner"); err == nil {
		t.Fatal("purging the owner was allowed")
	}
}

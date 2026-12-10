package sessions

import (
	"path/filepath"
	"testing"
)

func newPrincipalTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := NewStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func TestStampSessionPrincipal_FirstWriteWins(t *testing.T) {
	store := newPrincipalTestStore(t)
	s, err := store.GetOrCreateSession("user1", "telegram")
	if err != nil {
		t.Fatal(err)
	}
	before, _ := store.GetSession(s.Key)

	got, err := store.StampSessionPrincipal(s.Key, "owner")
	if err != nil || got != "owner" {
		t.Fatalf("first stamp = %q, %v", got, err)
	}
	// A later stamp never overwrites: it reports what is recorded.
	got, err = store.StampSessionPrincipal(s.Key, "m_rex")
	if err != nil || got != "owner" {
		t.Fatalf("second stamp = %q, %v; want owner kept", got, err)
	}
	after, err := store.GetSession(s.Key)
	if err != nil {
		t.Fatal(err)
	}
	if after.Context[ContextPrincipal] != "owner" {
		t.Fatalf("context = %v", after.Context)
	}
	if !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("stamping moved updated_at: %v -> %v", before.UpdatedAt, after.UpdatedAt)
	}
}

func TestStampSessionPrincipal_KeepsOtherKeys(t *testing.T) {
	store := newPrincipalTestStore(t)
	s, _ := store.GetOrCreateSession("user1", "telegram")
	if err := store.SetSessionContext(s.Key, "model", "m1"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StampSessionPrincipal(s.Key, "m_rex"); err != nil {
		t.Fatal(err)
	}
	got, _ := store.GetSession(s.Key)
	if got.Context["model"] != "m1" || got.Context[ContextPrincipal] != "m_rex" {
		t.Fatalf("context = %v", got.Context)
	}
}

func TestStampSessionPrincipal_Refusals(t *testing.T) {
	store := newPrincipalTestStore(t)
	s, _ := store.GetOrCreateSession("user1", "telegram")
	for _, bad := range []string{"", "Owner", "rex", "m_"} {
		if _, err := store.StampSessionPrincipal(s.Key, bad); err == nil {
			t.Errorf("stamp %q accepted", bad)
		}
	}
	if _, err := store.StampSessionPrincipal("no_such_session", "owner"); err == nil {
		t.Error("stamp on a missing session succeeded")
	}
	got, _ := store.GetSession(s.Key)
	if _, ok := got.Context[ContextPrincipal]; ok {
		t.Fatalf("a refused stamp wrote the key: %v", got.Context)
	}
}

func TestGenericSettersRefusePrincipal(t *testing.T) {
	store := newPrincipalTestStore(t)
	s, _ := store.GetOrCreateSession("user1", "telegram")
	if _, err := store.StampSessionPrincipal(s.Key, "m_rex"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetSessionContext(s.Key, ContextPrincipal, "owner"); err == nil {
		t.Error("SetSessionContext wrote the principal")
	}
	if err := store.SetSessionContextBatch(s.Key, map[string]string{"model": "x", ContextPrincipal: "owner"}); err == nil {
		t.Error("SetSessionContextBatch wrote the principal")
	}
	got, _ := store.GetSession(s.Key)
	if got.Context[ContextPrincipal] != "m_rex" || got.Context["model"] == "x" {
		t.Fatalf("context changed by a refused write: %v", got.Context)
	}
}

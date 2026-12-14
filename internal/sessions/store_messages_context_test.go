package sessions

import "testing"

func TestAddMessageWithContextIsOneWrite(t *testing.T) {
	store, session := newCompactionTestStore(t)
	before, err := store.GetSession(session.Key)
	if err != nil {
		t.Fatal(err)
	}
	m, err := store.AddMessageWithContext(session.Key, "assistant", "hello", nil,
		map[string]string{"session_total_cost": "0.250000", "session_request_count": "3"})
	if err != nil || m == nil {
		t.Fatalf("AddMessageWithContext: %v", err)
	}
	got, err := store.GetSession(session.Key)
	if err != nil {
		t.Fatal(err)
	}
	if got.Context["session_total_cost"] != "0.250000" || got.Context["session_request_count"] != "3" {
		t.Errorf("context = %v", got.Context)
	}
	if got.MessageCount != before.MessageCount+1 {
		t.Errorf("message count = %d, want %d", got.MessageCount, before.MessageCount+1)
	}

	// The principal stamp is refused here as in SetSessionContextBatch,
	// and nothing is stored.
	if _, err := store.AddMessageWithContext(session.Key, "assistant", "x", nil, map[string]string{ContextPrincipal: "owner"}); err == nil {
		t.Error("principal key accepted")
	}
	// A missing session fails the whole write: no context, no message.
	if _, err := store.AddMessageWithContext("no_such_session", "assistant", "x", nil, map[string]string{"k": "v"}); err == nil {
		t.Error("write to a missing session succeeded")
	}
	after, _ := store.GetSession(session.Key)
	if after.MessageCount != got.MessageCount {
		t.Errorf("message count moved to %d after refused writes", after.MessageCount)
	}
}

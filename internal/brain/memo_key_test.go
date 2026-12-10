package brain

import (
	"context"
	"testing"
)

// A thread memo copy leaves no trace when deleted: no brain_history row,
// no brain_archive row. Other keys are still archived.
func TestDeleteMemoKeyKeepsNoCopy(t *testing.T) {
	b := newTestBrain(t)
	ctx := context.Background()
	for _, k := range []string{MemoKeyPrefix + "memo-0123456789abcdef0123", "plain.fact"} {
		if err := b.Store(ctx, k, "first", TierLongTerm, "system:thread_memo"); err != nil {
			t.Fatal(err)
		}
		if err := b.Store(ctx, k, "second", TierLongTerm, "system:thread_memo"); err != nil {
			t.Fatal(err)
		}
		if _, err := b.db.Exec(`INSERT INTO brain_archive (key, value, source, tier, salience, reason, archived_at)
			VALUES (?, 'old', '', 'longterm', 0.1, 'test', datetime('now'))`, k); err != nil {
			t.Fatal(err)
		}
		if err := b.Delete(ctx, k); err != nil {
			t.Fatal(err)
		}
	}
	count := func(q, k string) int {
		var n int
		if err := b.db.QueryRow(q, k).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	memo := MemoKeyPrefix + "memo-0123456789abcdef0123"
	if count(`SELECT COUNT(*) FROM brain_history WHERE key = ?`, memo) != 0 || count(`SELECT COUNT(*) FROM brain_archive WHERE key = ?`, memo) != 0 {
		t.Fatal("a deleted memo copy left text behind")
	}
	if count(`SELECT COUNT(*) FROM brain_history WHERE key = ?`, "plain.fact") == 0 {
		t.Fatal("an ordinary deletion is no longer kept in history")
	}
	if !IsMemoKey(memo) || IsMemoKey("plain.fact") {
		t.Fatal("IsMemoKey")
	}
}

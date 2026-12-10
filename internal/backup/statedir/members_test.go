package statedir

import (
	"path/filepath"
	"testing"
)

// Multi-user phase 2: a member's directory is backed up by the
// include-by-default walk. Their brain.db is a SQLite file and so is
// snapshotted (never copied raw, its WAL left out), their notes, profile
// and ledger are plain files, and nothing there is a credential.
func TestScan_MemberStores(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "members", "members.json"), `{"version":1}`, 0o600)
	fakeSQLite(t, filepath.Join(root, "members", "m_ana", "brain.db"))
	write(t, filepath.Join(root, "members", "m_ana", "brain.db-wal"), "wal", 0o600)
	write(t, filepath.Join(root, "members", "m_ana", "notes", "groceries.md"), "milk", 0o600)
	write(t, filepath.Join(root, "members", "m_ana", "profile.md"), "tea", 0o600)
	write(t, filepath.Join(root, "members", "m_ana", "usage.json"), "{}", 0o600)

	plan, err := Scan(Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	entries := map[string]Entry{}
	for _, e := range plan.Entries {
		entries[e.Rel] = e
	}
	if e, ok := entries["members/m_ana/brain.db"]; !ok || !e.SQLite || e.Secret {
		t.Fatalf("member brain.db planned as %+v (ok=%v)", e, ok)
	}
	for _, rel := range []string{"members/members.json", "members/m_ana/notes/groceries.md", "members/m_ana/profile.md", "members/m_ana/usage.json"} {
		if e, ok := entries[rel]; !ok || e.SQLite || e.Secret || IsSecret(rel) {
			t.Errorf("%s planned as %+v (ok=%v)", rel, e, ok)
		}
	}
	if _, ok := entries["members/m_ana/brain.db-wal"]; ok {
		t.Error("the member brain's WAL is copied raw")
	}
	excluded := false
	for _, x := range plan.Excluded {
		if x.Path == "members/m_ana/brain.db-wal" && x.Reason == ReasonSidecar {
			excluded = true
		}
	}
	if !excluded {
		t.Errorf("WAL not excluded as a sidecar: %+v", plan.Excluded)
	}
}

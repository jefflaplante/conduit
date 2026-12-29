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

// Phase 3: the household space is backed up the same way: shared.db is a
// SQLite file and so is snapshotted (its WAL left out), published.md is a
// plain file, and neither is a credential.
func TestScan_HouseholdSpace(t *testing.T) {
	root := t.TempDir()
	fakeSQLite(t, filepath.Join(root, "members", "shared", "shared.db"))
	write(t, filepath.Join(root, "members", "shared", "shared.db-wal"), "wal", 0o600)
	write(t, filepath.Join(root, "members", "shared", "published.md"), "Trash day is Monday.", 0o600)
	plan, err := Scan(Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	entries := map[string]Entry{}
	for _, e := range plan.Entries {
		entries[e.Rel] = e
	}
	if e, ok := entries["members/shared/shared.db"]; !ok || !e.SQLite || e.Secret {
		t.Fatalf("shared.db planned as %+v (ok=%v)", e, ok)
	}
	if e, ok := entries["members/shared/published.md"]; !ok || e.SQLite || e.Secret {
		t.Fatalf("published.md planned as %+v (ok=%v)", e, ok)
	}
	if _, ok := entries["members/shared/shared.db-wal"]; ok {
		t.Fatal("the household WAL is copied raw")
	}
}

// Members' own plugin instances follow the owner's rule: out unless asked
// for or named; the rest of a member's directory stays in.
func TestScan_MemberPluginData(t *testing.T) {
	root := t.TempDir()
	pd := filepath.Join(root, "members", "m_alice", "plugin-data")
	for _, f := range []string{"acme/a.txt", "acme/x.lock", "other/b.txt", ".tmp/acme/t", "loose"} {
		write(t, filepath.Join(pd, filepath.FromSlash(f)), "x", 0o600)
	}
	write(t, filepath.Join(root, "members", "m_alice", "notes", "plugin-data.md"), "x", 0o600)
	const at = "members/m_alice/plugin-data"
	has := func(o Options, want ...string) {
		t.Helper()
		o.Root = root
		plan, err := Scan(o)
		if err != nil {
			t.Fatal(err)
		}
		got := rels(plan)
		if _, ok := got["members/m_alice/notes/plugin-data.md"]; !ok {
			t.Error("the member's note is not planned")
		}
		n := 0
		for rel, e := range got {
			if len(rel) > len(at) && rel[:len(at)] == at && !e.Dir {
				n++
			}
		}
		for _, w := range want {
			if _, ok := got[at+"/"+w]; !ok {
				t.Errorf("%s not planned", w)
			}
		}
		if n != len(want) {
			t.Errorf("%d plugin files planned, want %d", n, len(want))
		}
	}
	has(Options{})
	has(Options{PluginData: []string{"acme"}}, "acme/a.txt")
	has(Options{IncludePluginData: true}, "acme/a.txt", "other/b.txt", ".tmp/acme/t", "loose")
}

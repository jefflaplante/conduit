package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Review M2: a denied tree is refused by Resolve and CheckWrite whatever
// the roots say, through symlinks and relative paths, and only it.
func TestDeniedTree(t *testing.T) {
	root := t.TempDir()
	members := filepath.Join(root, "members")
	if err := os.MkdirAll(filepath.Join(members, "m_ana"), 0o700); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(root, "workspace")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(other, "link")
	if err := os.Symlink(members, link); err != nil {
		t.Fatal(err)
	}
	DenyTree(members)
	t.Cleanup(ResetDenied)
	sb := New(other, []string{root})
	for _, p := range []string{members, filepath.Join(members, "m_ana", "profile.md"), filepath.Join(link, "m_ana"),
		filepath.Join(other, "..", "members", "m_ana", "new.md")} {
		if _, err := sb.Resolve(p); !errors.Is(err, ErrDenied) {
			t.Errorf("Resolve(%s) = %v", p, err)
		}
		if err := CheckWrite(p); !errors.Is(err, ErrDenied) {
			t.Errorf("CheckWrite(%s) = %v", p, err)
		}
	}
	for _, p := range []string{filepath.Join(other, "x.md"), filepath.Join(root, "membersx")} {
		if _, err := sb.Resolve(p); err != nil {
			t.Errorf("Resolve(%s) refused: %v", p, err)
		}
	}
}

// Phase 3: the household space (members/shared/shared.db and
// published.md) is inside the denied tree, existing or not, so the
// owner's file tools never read it: Shared is the only way in.
func TestDeniedTree_HouseholdSpace(t *testing.T) {
	root := t.TempDir()
	members := filepath.Join(root, "members")
	DenyTree(members)
	t.Cleanup(ResetDenied)
	sb := New(root, []string{root})
	for _, name := range []string{"shared.db", "published.md", "shared.db-wal"} {
		p := filepath.Join(members, "shared", name)
		if _, err := sb.Resolve(p); !errors.Is(err, ErrDenied) {
			t.Errorf("Resolve(%s) before it exists = %v", p, err)
		}
	}
	if err := os.MkdirAll(filepath.Join(members, "shared"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(members, "shared", "published.md"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"shared.db", "published.md"} {
		p := filepath.Join(members, "shared", name)
		if _, err := sb.Resolve(p); !errors.Is(err, ErrDenied) {
			t.Errorf("Resolve(%s) = %v", p, err)
		}
		if err := CheckWrite(p); !errors.Is(err, ErrDenied) {
			t.Errorf("CheckWrite(%s) = %v", p, err)
		}
	}
}

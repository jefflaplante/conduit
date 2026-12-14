package gateway

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDefaultBeadsDirPrefersWorkspace(t *testing.T) {
	ws := t.TempDir()
	if got := defaultBeadsDir(ws); got != ".beads" {
		t.Errorf("no workspace beads: got %q, want .beads", got)
	}
	if got := defaultBeadsDir(""); got != ".beads" {
		t.Errorf("no workspace: got %q", got)
	}
	dir := filepath.Join(ws, ".beads")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := defaultBeadsDir(ws); got != ".beads" {
		t.Errorf("empty workspace .beads: got %q, want .beads", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "issues.jsonl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := defaultBeadsDir(ws); got != dir {
		t.Errorf("got %q, want %q", got, dir)
	}
}

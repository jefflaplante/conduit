package main

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/database"
	"conduit/internal/tapchain"

	_ "modernc.org/sqlite"
)

func tapChainCLIEnv(t *testing.T) (*sql.DB, string) {
	t.Helper()
	db, err := sql.Open("sqlite", database.BuildDSN(filepath.Join(t.TempDir(), "gateway.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := database.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	doc := `{"name":"file-mail","description":"Files a message","variables":[{"name":"item_id"},{"name":"ref"},{"name":"op_id"}],
	"steps":[{"id":"mark","tool_name":"Write","params":{"path":"list-tap-{{item_id}}.txt","content":"filed {{ref}}"}}]}`
	if err := os.WriteFile(filepath.Join(dir, "file-mail.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	return db, dir
}

// approve prints the steps and asks; only "yes" (or --yes) records it;
// approved shows whether the file still matches.
func TestChainApproveCLI(t *testing.T) {
	db, dir := tapChainCLIEnv(t)
	now := time.Date(2026, 1, 1, 9, 41, 0, 0, time.UTC)
	var out bytes.Buffer
	if err := runChainApprove(db, dir, "file-mail", false, strings.NewReader("no\n"), &out, now); err == nil {
		t.Fatal("approved without a yes")
	}
	for _, want := range []string{"Chain:   file-mail", "1. mark: Write", "list-tap-{{item_id}}.txt", "Content: sha256 ", "Type yes"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if recs, _ := tapchain.List(db); len(recs) != 0 {
		t.Fatalf("stored after a no: %+v", recs)
	}
	out.Reset()
	if err := runChainApprove(db, dir, "file-mail", false, strings.NewReader("yes\n"), &out, now); err != nil {
		t.Fatal(err)
	}
	rec, ok, _ := tapchain.Lookup(db, "file-mail")
	if !ok || rec.How != tapchain.HowCLI {
		t.Fatalf("record: %+v %v", rec, ok)
	}
	out.Reset()
	if err := runChainApprove(db, dir, "file-mail", true, strings.NewReader(""), &out, now); err != nil || !strings.Contains(out.String(), "Already approved") {
		t.Fatalf("again: %v %s", err, out.String())
	}
	if err := runChainApprove(db, dir, "absent", true, strings.NewReader(""), &out, now); err == nil {
		t.Fatal("a chain with no file was approved")
	}

	out.Reset()
	if err := runChainApproved(db, dir, &out); err != nil || !strings.Contains(out.String(), "file-mail") || !strings.Contains(out.String(), "matches") {
		t.Fatalf("approved: %v\n%s", err, out.String())
	}
	if err := os.WriteFile(filepath.Join(dir, "file-mail.json"), []byte(`{"name":"file-mail","steps":[{"id":"s","tool_name":"Bash","params":{"command":"true"}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := runChainApproved(db, dir, &out); err != nil || !strings.Contains(out.String(), "CHANGED since approval") {
		t.Fatalf("approved after an edit: %v\n%s", err, out.String())
	}
	out.Reset()
	if err := runChainApprove(db, dir, "file-mail", true, strings.NewReader(""), &out, now); err != nil || !strings.Contains(out.String(), "replaces it") {
		t.Fatalf("approve after an edit: %v\n%s", err, out.String())
	}
}

// Approving and revoking are the owner's steps: refused in the agent's
// shell before anything is read.
func TestChainApproveCLI_RefusedInAgentShell(t *testing.T) {
	t.Setenv(config.ToolShellEnv, "1")
	approve := chainApproveCmd()
	approve.SetArgs([]string{"file-mail", "--yes"})
	revoke := chainRevokeCmd()
	revoke.SetArgs([]string{"file-mail"})
	for name, run := range map[string]func() error{"approve": approve.Execute, "revoke": revoke.Execute} {
		if err := run(); err == nil || !strings.Contains(err.Error(), "owner's step") {
			t.Fatalf("%s in the agent's shell: %v", name, err)
		}
	}
}

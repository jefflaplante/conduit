package tapchain

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/chain"
	"conduit/internal/database"

	_ "modernc.org/sqlite"
)

const fileMail = `{"name":"file-mail","description":"Files a message",
 "variables":[{"name":"item_id"},{"name":"ref"},{"name":"op_id"}],
 "steps":[{"id":"mark","tool_name":"Write","params":{"path":"list-tap-{{item_id}}.txt","content":"filed {{ref}}"}}]}`

func write(t *testing.T, dir, name, doc string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name+".json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
}

func testDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", database.BuildDSN(filepath.Join(t.TempDir(), "gateway.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := database.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	return db
}

// The hash follows what the chain does, not how its file is laid out.
func TestHashIsCanonical(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "file-mail", fileMail)
	_, base, err := Load(dir, "file-mail")
	if err != nil || len(base) != 64 {
		t.Fatalf("load: %q %v", base, err)
	}
	same := []string{
		// Other whitespace, keys in another order, a field the runner ignores.
		`{
  "steps": [ {"params": {"content": "filed {{ref}}", "path": "list-tap-{{item_id}}.txt"}, "tool_name": "Write", "id": "mark"} ],
  "variables": [{"name":"item_id"},{"name":"ref"},{"name":"op_id"}],
  "description": "Files a message", "name": "file-mail", "comment": "ignored"
}`,
	}
	for i, doc := range same {
		write(t, dir, "file-mail", doc)
		if _, got, err := Load(dir, "file-mail"); err != nil || got != base {
			t.Errorf("same content %d: hash changed (%v)", i, err)
		}
	}
	for what, doc := range map[string]string{
		"a parameter":   strings.Replace(fileMail, "filed {{ref}}", "filed {{ref}} and more", 1),
		"the path":      strings.Replace(fileMail, "list-tap-", "../list-tap-", 1),
		"the tool":      strings.Replace(fileMail, `"Write"`, `"Bash"`, 1),
		"a new step":    strings.Replace(fileMail, `}]}`, `},{"id":"two","tool_name":"Write","params":{"path":"b.txt","content":"x"}}]}`, 1),
		"on_error":      strings.Replace(fileMail, `"id":"mark",`, `"id":"mark","on_error":"skip",`, 1),
		"a new param":   strings.Replace(fileMail, `"content":`, `"mode":"append","content":`, 1),
		"a default":     strings.Replace(fileMail, `{"name":"ref"}`, `{"name":"ref","default":"x"}`, 1),
		"a description": strings.Replace(fileMail, "Files a message", "Files a message.", 1),
	} {
		write(t, dir, "file-mail", doc)
		if _, got, err := Load(dir, "file-mail"); err != nil || got == base {
			t.Errorf("changing %s kept the hash (%v)", what, err)
		}
	}
}

func TestLoadRefuses(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := Load(dir, "file-mail"); err == nil {
		t.Fatal("a missing chain loaded")
	}
	write(t, dir, "file-mail", strings.Replace(fileMail, `"name":"file-mail"`, `"name":"other"`, 1))
	if _, _, err := Load(dir, "file-mail"); err == nil || !strings.Contains(err.Error(), "is named") {
		t.Fatalf("a file with another name: %v", err)
	}
	write(t, dir, "file-mail", strings.Replace(fileMail, `"Write"`, `"chain"`, 1))
	if _, _, err := Load(dir, "file-mail"); err == nil || !strings.Contains(err.Error(), "another chain") {
		t.Fatalf("a chain that runs a chain: %v", err)
	}
	write(t, dir, "file-mail", `{"name":"file-mail","steps":[]}`)
	if _, _, err := Load(dir, "file-mail"); err == nil {
		t.Fatal("a chain with no steps loaded")
	}
}

// The store and the gate: nothing without a record, nothing with a record
// for other content, and the caller's own validation counts.
func TestApprovalsAndCheck(t *testing.T) {
	db := testDB(t)
	dir := t.TempDir()
	write(t, dir, "file-mail", fileMail)
	now := time.Date(2026, 1, 1, 9, 41, 0, 0, time.UTC)

	v := Check(db, dir, "file-mail", nil)
	if v.Reason == "" || !v.NeedsApproval || v.Changed || v.Chain == nil {
		t.Fatalf("unapproved: %+v", v)
	}
	if err := Approve(db, "file-mail", "short", HowCLI, now); err == nil {
		t.Fatal("a bad hash was stored")
	}
	if err := Approve(db, "file-mail", v.SHA256, "agent", now); err == nil {
		t.Fatal("an unknown way of approving was stored")
	}
	if err := Approve(db, "file-mail", v.SHA256, HowPrompt, now); err != nil {
		t.Fatal(err)
	}
	if got := Check(db, dir, "file-mail", nil); got.Reason != "" || got.SHA256 != v.SHA256 {
		t.Fatalf("approved: %+v", got)
	}
	rec, ok, err := Lookup(db, "file-mail")
	if err != nil || !ok || rec.How != HowPrompt || !rec.ApprovedAt.Equal(now) {
		t.Fatalf("record: %+v %v %v", rec, ok, err)
	}
	// The caller's validation (the tool registry) still decides.
	if got := Check(db, dir, "file-mail", func(*chain.Chain) error { return os.ErrNotExist }); got.Reason == "" || got.NeedsApproval {
		t.Fatalf("invalid for the caller: %+v", got)
	}
	// Edited after approval.
	write(t, dir, "file-mail", strings.Replace(fileMail, "filed {{ref}}", "sent {{ref}} elsewhere", 1))
	if got := Check(db, dir, "file-mail", nil); got.Reason == "" || !got.Changed || !got.NeedsApproval {
		t.Fatalf("edited: %+v", got)
	}
	// Approved again by the CLI: one row, replaced.
	_, sum, _ := Load(dir, "file-mail")
	if err := Approve(db, "file-mail", sum, HowCLI, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	recs, err := List(db)
	if err != nil || len(recs) != 1 || recs[0].SHA256 != sum || recs[0].How != HowCLI {
		t.Fatalf("list: %+v %v", recs, err)
	}
	if had, err := Revoke(db, "file-mail"); err != nil || !had {
		t.Fatalf("revoke: %v %v", had, err)
	}
	if had, _ := Revoke(db, "file-mail"); had {
		t.Fatal("revoked twice")
	}
	if got := Check(db, dir, "file-mail", nil); got.Reason == "" {
		t.Fatal("runs after revoke")
	}
	if got := Check(nil, dir, "file-mail", nil); got.Reason == "" {
		t.Fatal("runs with no database")
	}
}

func TestStepsAreBounded(t *testing.T) {
	c := &chain.Chain{Name: "big", Steps: []chain.ChainStep{{ID: "s", ToolName: "Write",
		Params: map[string]interface{}{"content": strings.Repeat("x", 2000), "a": 1}}}}
	st := Steps(c)
	if len(st) != 1 || !st[0].Cut || len([]rune(st[0].Params)) != MaxStepText || !strings.HasPrefix(st[0].Params, "a=1 content=") {
		t.Fatalf("steps: %+v", st)
	}
	if !strings.Contains(st[0].Line(), "cut") {
		t.Fatalf("line: %s", st[0].Line())
	}
}

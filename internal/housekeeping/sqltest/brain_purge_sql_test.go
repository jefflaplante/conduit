package sqltest

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/housekeeping"
)

// memberBrain writes a minimal brain.db: brain_ltm with or without
// expires_at, one expired, one future and one permanent entry.
func memberBrain(t *testing.T, path string, withTTL bool) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stmt := `CREATE TABLE brain_ltm (key TEXT PRIMARY KEY, value TEXT)`
	if withTTL {
		stmt = `CREATE TABLE brain_ltm (key TEXT PRIMARY KEY, value TEXT, expires_at TEXT)`
	}
	if _, err := db.Exec(stmt); err != nil {
		t.Fatal(err)
	}
	if !withTTL {
		if _, err := db.Exec(`INSERT INTO brain_ltm VALUES ('projects.alpha', 'synthetic')`); err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, q := range []string{
		`INSERT INTO brain_ltm VALUES ('old', 'synthetic', '2020-01-01 00:00:00.000')`,
		`INSERT INTO brain_ltm VALUES ('future', 'synthetic', '2999-01-01 00:00:00.000')`,
		`INSERT INTO brain_ltm VALUES ('forever', 'synthetic', NULL)`,
		`CREATE TABLE brain_relationships (key_a TEXT NOT NULL, key_b TEXT NOT NULL, PRIMARY KEY (key_a, key_b))`,
		`INSERT INTO brain_relationships VALUES ('old', 'future'), ('future', 'forever')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBrainExpiredPurge(t *testing.T) {
	dir := t.TempDir()
	alpha := filepath.Join(dir, "m_alpha", "brain.db")
	beta := filepath.Join(dir, "m_beta", "brain.db")
	owner := filepath.Join(dir, "brain.db")
	for _, p := range []string{alpha, beta} {
		mkdirFor(t, p)
	}
	memberBrain(t, alpha, true)
	memberBrain(t, beta, false) // pre-TTL brain: skipped
	memberBrain(t, owner, true) // the owner's brain is REM's, not this task's
	care := &housekeeping.DBCare{Open: opener, Targets: func() []housekeeping.DBTarget {
		return []housekeeping.DBTarget{
			{Name: "brain", Kind: housekeeping.KindBrain, Path: owner},
			{Name: "member_brain:m_alpha", Kind: housekeeping.KindMemberBrain, Path: alpha, Member: "m_alpha"},
			{Name: "member_brain:m_beta", Kind: housekeeping.KindMemberBrain, Path: beta, Member: "m_beta"},
		}
	}}
	task := &housekeeping.BrainExpiredPurgeTask{Care: care}
	if err := housekeeping.NewRegistry().Register(task); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	res := task.Run(ctx, true)
	if !res.OK || !strings.Contains(res.Summary, "would delete 1 ") || len(res.Deleted) != 0 {
		t.Fatalf("dry = %+v", res)
	}
	res = task.Run(ctx, false)
	if !res.OK || res.Removed != 1 || len(res.Deleted) != 1 || len(res.Deleted[0].IDs) != 1 {
		t.Fatalf("apply = %+v", res)
	}
	for _, s := range append([]string{res.Summary}, res.Deleted[0].IDs...) {
		if strings.Contains(s, "m_alpha") || strings.Contains(s, "old") {
			t.Fatalf("member id or key leaked: %q", s)
		}
	}
	count := func(p string) int {
		db, err := sql.Open("sqlite", p)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM brain_ltm`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	var edges int
	if db, err := sql.Open("sqlite", alpha); err == nil {
		_ = db.QueryRow(`SELECT COUNT(*) FROM brain_relationships`).Scan(&edges)
		db.Close()
	}
	if edges != 1 {
		t.Fatalf("relationships left %d, want 1 (the one to the purged entry removed)", edges)
	}
	if count(alpha) != 2 || count(beta) != 1 || count(owner) != 3 {
		t.Fatalf("rows: alpha %d beta %d owner %d", count(alpha), count(beta), count(owner))
	}
	// No brain migration ran: the member brain has no brain_migrations table.
	db, _ := sql.Open("sqlite", alpha)
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'brain_migrations'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("brain migrations ran (%d, %v)", n, err)
	}
}

func mkdirFor(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
}

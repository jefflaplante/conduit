package main

import (
	"bytes"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/database"
)

func TestHomeRulesCLI(t *testing.T) {
	db, err := sql.Open("sqlite", database.BuildDSN(filepath.Join(t.TempDir(), "gateway.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := database.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO surface_home_pages (id, name, pos) VALUES ('main', 'Home', 0), ('music', 'Music', 1)`,
		`INSERT INTO home_rules (id, pos, match, "set") VALUES ('wide', 0, '{"match":[{"plugin":"alpha"}]}', '{"set":{"span":2,"max_height":400}}')`,
		`INSERT INTO surface_home_widgets (id, title, root, page, ord, span, overrides) VALUES
			('plugin.alpha.now', 'Now', '{"type":"divider"}', 'music', 10, 2, '{"set":{"page":"music"},"was":{"page":"main"}}')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := runHomeRulesList(db, false, &out); err != nil || !strings.Contains(out.String(), `1  wide  {"id":"wide"`) {
		t.Fatalf("list = %q %v", out.String(), err)
	}
	out.Reset()
	if err := runHomeRulesExplain(db, "plugin.alpha.now", false, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"page        music  override (otherwise main)", "span        2      rule wide", "max_height  400    rule wide"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("explain lacks %q:\n%s", want, out.String())
		}
	}
	if err := runHomeRulesExplain(db, "ghost", false, &out); err == nil {
		t.Error("an unknown tile was explained")
	}
}

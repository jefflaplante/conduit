package settings

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"conduit/internal/database"

	_ "modernc.org/sqlite"
)

const testFile = `{
  "port": 19999,
  "ai": {
    "default_provider": "alpha",
    "providers": [
      {"name": "alpha", "type": "openai", "api_key": "${SETTINGS_TEST_KEY}", "base_url": "http://127.0.0.1:1", "model": "model-a", "timeout_seconds": 300}
    ],
    "subagent_default_model": "model-a"
  },
  "tool_policy": {"classes": {"message.group": "ask"}},
  "tools": {"enabled_tools": ["Read"], "max_tool_chains": 25, "sandbox": {"allowed_paths": ["/tmp"]}}
}`

func newTestStore(t *testing.T, key string) (*Store, *sql.DB) {
	t.Helper()
	t.Setenv("SETTINGS_TEST_KEY", "synthetic-key")
	db, err := sql.Open("sqlite", database.BuildDSN(filepath.Join(t.TempDir(), "gateway.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := NewStore(db, []byte(key))
	if err := s.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s, db
}

func TestClassify(t *testing.T) {
	cases := map[string]Tier{
		`ai.providers.alpha.model`:            TierAgent,
		`ai.pricing_overrides."model-a.1"`:    TierAgent,
		`ai.call_log.enabled`:                 TierAgent,
		`ai.subagent_default_model`:           TierAgent,
		`tool_policy.classes."message.dm"`:    TierOwner,
		`tool_policy.default`:                 TierOwner,
		`tool_policy.recipients."email.send"`: TierOwner,
	}
	for k, want := range cases {
		if got, ok := Classify(ParseKey(k)); !ok || got != want {
			t.Errorf("Classify(%s) = %v, %v; want %v", k, got, ok, want)
		}
	}
	for _, k := range []string{"port", "tool_policy.mode", "tool_policy.owner_targets", "ai.providers.alpha.type",
		"ai.providers.alpha", "ai.providers", "home.enabled", "threads.deletion", "tool_policy"} {
		if _, ok := Classify(ParseKey(k)); ok {
			t.Errorf("%s is a runtime key", k)
		}
	}
	if got := FormatKey(ParseKey(`tool_policy.classes."message.dm"`)); got != `tool_policy.classes."message.dm"` {
		t.Errorf("round trip = %s", got)
	}
}

func TestStoreOverlayAndHistory(t *testing.T) {
	ctx := context.Background()
	s, _ := newTestStore(t, "k1")
	if _, err := s.Apply(ctx, []Change{{Path: []string{"port"}, Value: 1.0}}, Actor{}); err == nil {
		t.Fatal("a file-only key was stored")
	}
	rev, err := s.Apply(ctx, []Change{
		{Path: []string{"ai", "providers", "alpha", "model"}, Value: "model-b"},
		{Path: []string{"tool_policy", "classes", "message.group"}, Value: "deny"},
		{Path: []string{"ai", "subagent_default_model"}, Delete: true},
	}, Actor{By: "owner", Source: "test"})
	if err != nil || rev != 3 || s.Rev(ctx) != 3 {
		t.Fatalf("apply: rev %d, %v", rev, err)
	}
	rows, err := s.List(ctx)
	if err != nil || len(rows) != 3 {
		t.Fatalf("list: %d rows, %v", len(rows), err)
	}
	res, err := Overlay([]byte(testFile), rows)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Applied) != 3 || len(res.Skipped) != 0 {
		t.Fatalf("applied %d skipped %+v", len(res.Applied), res.Skipped)
	}
	if got := res.Config.AI.Providers[0].Model; got != "model-b" {
		t.Errorf("model = %s", got)
	}
	if res.Config.ToolPolicy.Classes["message.group"] != "deny" || res.Config.AI.SubagentDefaultModel != "" {
		t.Errorf("overlay not in effect: %+v", res.Config.ToolPolicy)
	}
	if len(res.Shadowed) != 3 {
		t.Errorf("shadowed = %d, want 3 (the file sets all three differently)", len(res.Shadowed))
	}

	// Unset: the file's value applies again.
	if _, err := s.Apply(ctx, []Change{{Path: []string{"ai", "providers", "alpha", "model"}, Unset: true}}, Actor{By: "owner"}); err != nil {
		t.Fatal(err)
	}
	rows, _ = s.List(ctx)
	res, _ = Overlay([]byte(testFile), rows)
	if res.Config.AI.Providers[0].Model != "model-a" || len(rows) != 2 {
		t.Errorf("unset: model %s, %d rows", res.Config.AI.Providers[0].Model, len(rows))
	}
	hist, err := s.History(ctx, 10)
	if err != nil || len(hist) != 4 || hist[0].Action != "unset" || hist[0].OldValue != `"model-b"` {
		t.Fatalf("history: %+v, %v", hist, err)
	}
}

func TestOverlaySkipsBadRows(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStore(t, "k1")
	if _, err := s.Apply(ctx, []Change{
		{Path: []string{"ai", "providers", "gone", "model"}, Value: "m"},            // no such provider
		{Path: []string{"tool_policy", "classes", "message.group"}, Value: "maybe"}, // fails validation
		{Path: []string{"tool_policy", "default"}, Value: "ask"},
	}, Actor{}); err != nil {
		t.Fatal(err)
	}
	// A row changed past the store: its seal no longer matches.
	if _, err := db.Exec(`UPDATE settings SET value = '"allow"' WHERE key = ?`, encodeKey([]string{"tool_policy", "default"})); err != nil {
		t.Fatal(err)
	}
	rows, _ := s.List(ctx)
	res, err := Overlay([]byte(testFile), rows)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Applied) != 0 || len(res.Skipped) != 3 {
		t.Fatalf("applied %d, skipped %d", len(res.Applied), len(res.Skipped))
	}
	if res.Config.ToolPolicy.Default != "" || res.Config.ToolPolicy.Classes["message.group"] != "ask" {
		t.Errorf("a bad row took effect: %+v", res.Config.ToolPolicy)
	}
	// Another secret reads every row as invalid.
	other := NewStore(db, []byte("k2"))
	rows, _ = other.List(ctx)
	for _, r := range rows {
		if r.Valid {
			t.Errorf("%s valid under another key", r.Key())
		}
	}
	if _, err := NewStore(db, nil).Apply(ctx, []Change{{Path: []string{"tool_policy", "default"}, Value: "ask"}}, Actor{}); err != ErrNoSealKey {
		t.Errorf("write without a key: %v", err)
	}
}

func TestApplyReplacesRowsBelow(t *testing.T) {
	ctx := context.Background()
	s, _ := newTestStore(t, "k1")
	_, _ = s.Apply(ctx, []Change{{Path: []string{"ai", "call_log", "enabled"}, Value: true}}, Actor{})
	_, _ = s.Apply(ctx, []Change{{Path: []string{"ai", "call_log"}, Delete: true}}, Actor{})
	rows, _ := s.List(ctx)
	if len(rows) != 1 || !rows[0].Deleted || rows[0].Key() != "ai.call_log" {
		t.Fatalf("rows = %+v", rows)
	}
}

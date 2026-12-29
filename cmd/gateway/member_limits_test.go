package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/datadir"
	"conduit/internal/members"
)

const memberLimitsConfig = `{
  "port": 18789,
  "tools": {"max_tool_chains": 10, "enabled_tools": ["Read"]},
  "ai": {
    "default_provider": "local",
    "providers": [
      {"name": "local", "type": "ollama", "model": "llama3"},
      {"name": "anthropic", "type": "anthropic", "api_key": "x", "model": "claude-haiku-4-5"},
      {"name": "hidden", "type": "openai", "api_key": "x", "model": "small", "routable": false}
    ],
    "pricing_overrides": {"llama3": {"input_per_m_token": 1, "output_per_m_token": 1}}
  }
}`

func memberCLI(t *testing.T, cfg string) (root string, run func(args ...string) (string, error)) {
	t.Helper()
	root = t.TempDir()
	t.Setenv(datadir.EnvVar, root)
	oldCfg := cfgFile
	cfgFile = ""
	if cfg != "" {
		cfgFile = filepath.Join(root, "config.json")
		if err := os.WriteFile(cfgFile, []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { cfgFile = oldCfg })
	return root, func(args ...string) (string, error) {
		cmd := MemberRootCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return out.String(), err
	}
}

func limitsOf(t *testing.T, root, id string) members.Limits {
	t.Helper()
	f, err := members.Load(members.Path(root))
	if err != nil {
		t.Fatal(err)
	}
	m, _ := f.Get(id)
	return m.Limits
}

func TestMemberCLI_Limits(t *testing.T) {
	root, run := memberCLI(t, memberLimitsConfig)
	if _, err := run("add", "alice"); err != nil {
		t.Fatal(err)
	}
	before := limitsOf(t, root, "m_alice")
	if out, err := run("set", "alice", "--model", "anthropic/claude-haiku-4-5", "--models", "haiku, llama3", "--daily-usd", "1.50",
		"--monthly-usd", "20", "--turns-per-hour", "12", "--web-searches", "5"); err != nil {
		t.Fatalf("%s %v", out, err)
	}
	got := limitsOf(t, root, "m_alice")
	if got.Model != "anthropic/claude-haiku-4-5" || strings.Join(got.Models, "|") != "haiku|llama3" || got.DailyUSD != 1.5 ||
		got.MonthlyUSD != 20 || got.MaxTurnsPerHour != 12 || got.WebSearchPerDay != 5 || got.Memory != before.Memory {
		t.Fatalf("limits = %+v", got)
	}

	s := members.NewStore(root)
	if err := s.AddCost("m_alice", 0.42); err != nil {
		t.Fatal(err)
	}
	out, err := run("show", "alice")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"anthropic/claude-haiku-4-5", "haiku, llama3", "$0.42 of $1.50", "$0.42 of $20.00", "0 of 12", "0 of 5"} {
		if !strings.Contains(out, want) {
			t.Errorf("show lacks %q:\n%s", want, out)
		}
	}

	// Refused values change nothing.
	for _, bad := range [][]string{
		{"--daily-usd", "0"}, {"--daily-usd", "-1"}, {"--daily-usd", "NaN"}, {"--daily-usd", "lots"}, {"--daily-usd", "0.01"},
		{"--turns-per-hour", "0"}, {"--turns-per-hour", "1.5"}, {"--web-searches", "-2"},
		{"--models", ","}, {"--model", "haiku"}, {"--model", "nowhere/x"}, {"--model", "hidden/small"},
		{"--model", "anthropic/mystery-model"}, // no price
		{"--models", "llama3"},                 // leaves out their own model
	} {
		if _, err := run(append([]string{"set", "alice"}, bad...)...); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
	if now := limitsOf(t, root, "m_alice"); now.Model != got.Model || now.DailyUSD != got.DailyUSD || len(now.Models) != 2 {
		t.Fatalf("a refused value was written: %+v", now)
	}

	if out, err := run("set", "alice", "--model", "default", "--models", "default", "--daily-usd", "default", "--monthly-usd", "default",
		"--turns-per-hour", "default", "--web-searches", "default"); err != nil {
		t.Fatalf("%s %v", out, err)
	}
	if now := limitsOf(t, root, "m_alice"); now.Model != "" || now.Models != nil || now.DailyUSD != 0 || now.MonthlyUSD != 0 ||
		now.MaxTurnsPerHour != 0 || now.WebSearchPerDay != 0 {
		t.Fatalf("after default: %+v", now)
	}
	if out, _ := run("show", "alice"); !strings.Contains(out, "llama3 (the gateway's default)") || !strings.Contains(out, "(default)") {
		t.Fatalf("show = %s", out)
	}
	// A list that shuts out the default model is said aloud.
	if out, err := run("set", "alice", "--models", "haiku"); err != nil || !strings.Contains(out, "are refused until") {
		t.Fatalf("%q %v", out, err)
	}
	if _, err := run("show", "bob"); err == nil {
		t.Fatal("show of an unknown member succeeded")
	}
}

// Without a config the model is stored unchecked and the CLI says so; a
// damaged ledger is reported, not shown as nothing spent.
func TestMemberCLI_LimitsEdges(t *testing.T) {
	root, run := memberCLI(t, "")
	if _, err := run("add", "bob"); err != nil {
		t.Fatal(err)
	}
	if out, err := run("set", "bob", "--model", "anthropic/claude-haiku-4-5"); err != nil || !strings.Contains(out, "not checked") {
		t.Fatalf("%q %v", out, err)
	}
	if out, err := run("show", "bob"); err != nil || !strings.Contains(out, "$0.00 of") {
		t.Fatalf("show before any turn: %q %v", out, err)
	}
	dir := filepath.Join(members.Dir(root), "m_bob")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "usage.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := run("show", "bob")
	if err == nil || !strings.Contains(out, "unknown of") {
		t.Fatalf("damaged ledger: %q %v", out, err)
	}
}

func TestMemberSet_Reminders(t *testing.T) {
	root, run := memberCLI(t, memberLimitsConfig)
	if _, err := run("add", "ana"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		value, shown string
		want         int
	}{{"5", "at most 5\n", 5}, {"off", "off\n", -1}, {"default", "at most 20 (default)", 0}} {
		if out, err := run("set", "ana", "--reminders", c.value); err != nil {
			t.Fatal(out, err)
		}
		if got := limitsOf(t, root, "m_ana").MaxReminders; got != c.want {
			t.Fatalf("%s: %d", c.value, got)
		}
		if out, err := run("show", "ana"); err != nil || !strings.Contains(out, c.shown) {
			t.Fatalf("%s: %v\n%s", c.value, err, out)
		}
	}
	if _, err := run("set", "ana", "--reminders", "0"); err == nil {
		t.Fatal("0 accepted")
	}
}

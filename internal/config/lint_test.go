package config

import (
	"fmt"
	"strings"
	"testing"
)

// lintBase is a config that loads; tests splice extra top-level keys in.
const lintBase = `{
  "port": 19999,
  "tools": {
    "enabled_tools": ["Read"],
    "max_tool_chains": 25,
    "sandbox": {"workspace_dir": "./workspace", "allowed_paths": ["./workspace"]}
  }%s
}
`

func lintDoc(extra string) []byte { return []byte(fmt.Sprintf(lintBase, extra)) }

func findingsOf(rep *LintReport, code string) []LintFinding {
	var out []LintFinding
	for _, f := range rep.Findings {
		if f.Code == code {
			out = append(out, f)
		}
	}
	return out
}

func TestLintCleanConfig(t *testing.T) {
	raw, err := FormatDocument(lintDoc(""))
	if err != nil {
		t.Fatal(err)
	}
	rep := Lint(raw)
	if len(rep.Findings) != 0 || len(rep.NotChecked) != 0 {
		t.Fatalf("clean config has findings: %+v, not checked %v", rep.Findings, rep.NotChecked)
	}
}

func TestLintSyntaxError(t *testing.T) {
	rep := Lint([]byte("{\n  \"port\": 19999,\n  \"tools\": {,}\n}\n"))
	fs := findingsOf(rep, LintSyntax)
	if len(fs) != 1 || fs[0].Line != 3 || fs[0].Severity != LintError {
		t.Fatalf("syntax findings = %+v", rep.Findings)
	}
	if rep.Errors != 1 || len(rep.NotChecked) == 0 {
		t.Fatalf("errors = %d, not checked = %v", rep.Errors, rep.NotChecked)
	}
}

func TestLintDuplicateAndUnknownKeys(t *testing.T) {
	rep := Lint(lintDoc(`,
  "port": 19998,
  "maintenace": {"retention_days": 3},
  "mqtt": {"enabled": false, "brokr_url": "tcp://broker.example:1883"},
  "zzz_not_a_key": 1`))
	dup := findingsOf(rep, LintDuplicateKey)
	if len(dup) != 1 || dup[0].Path != "port" || dup[0].Line != 8 || !strings.Contains(dup[0].Message, "line 2") {
		t.Fatalf("duplicate findings = %+v", dup)
	}
	unk := findingsOf(rep, LintUnknownKey)
	got := map[string]string{}
	for _, f := range unk {
		got[f.Path] = f.Fix
	}
	if len(got) != 3 || got["maintenace"] != "rename it to maintenance" || got["zzz_not_a_key"] != "remove it" {
		t.Fatalf("unknown findings = %+v", unk)
	}
	if _, ok := got["mqtt.brokr_url"]; !ok {
		t.Fatalf("nested unknown key not found: %+v", unk)
	}
	for _, f := range unk {
		if f.Severity != LintWarning || f.Line == 0 {
			t.Errorf("unknown key finding %+v: want a warning with a line", f)
		}
	}
	if in := findingsOf(rep, LintInactive); len(in) != 1 || in[0].Path != "mqtt" {
		t.Fatalf("inactive findings = %+v", in)
	}
}

func TestLintTypeErrors(t *testing.T) {
	rep := Lint([]byte("{\n  \"port\": \"19999\",\n  \"tools\": {\"enabled_tools\": \"Read\"}\n}\n"))
	fs := findingsOf(rep, LintType)
	if len(fs) != 2 || fs[0].Path != "port" || fs[0].Line != 2 || fs[1].Path != "tools.enabled_tools" || fs[1].Line != 3 {
		t.Fatalf("type findings = %+v", fs)
	}
	if rep.Errors != 2 {
		t.Fatalf("errors = %d", rep.Errors)
	}
}

func TestLintValidationErrors(t *testing.T) {
	rep := Lint([]byte(`{"port": 19999, "tools": {"enabled_tools": ["Read"]}}`))
	fs := findingsOf(rep, LintInvalid)
	if len(fs) != 1 || !strings.Contains(fs[0].Message, "max_tool_chains") {
		t.Fatalf("invalid findings = %+v", rep.Findings)
	}
}

// `backup` on a plugin entry without private_data backs up nothing: lint
// reports what Validate refuses, and accepts the pair as a known key.
func TestLintPluginBackupNeedsPrivateData(t *testing.T) {
	rep := Lint(lintDoc(`,
  "plugins": {"entries": [{"name": "acme", "path": "/opt/acme/bin/acme", "backup": true}]}`))
	fs := findingsOf(rep, LintInvalid)
	if len(fs) != 1 || !strings.Contains(fs[0].Message, "backup: is only for an entry with private_data") {
		t.Fatalf("invalid findings = %+v", rep.Findings)
	}
	rep = Lint(lintDoc(`,
  "plugins": {"entries": [{"name": "acme", "path": "/opt/acme/bin/acme", "private_data": true, "backup": true}]}`))
	if rep.Errors != 0 || len(findingsOf(rep, LintUnknownKey)) != 0 || len(findingsOf(rep, LintDeadKey)) != 0 {
		t.Fatalf("a valid entry with backup has findings: %+v", rep.Findings)
	}
}

// agenda's own views show one person's calendars; only "family" is for all.
func TestLintAgendaHouseholdViews(t *testing.T) {
	doc := func(views string) []byte {
		return lintDoc(`,
  "plugins": {"entries": [{"name": "agenda", "path": "/opt/agenda", "tiles": ["today", "family"], "household_views": [` + views + `]}]}`)
	}
	if fs := findingsOf(Lint(doc(`"family"`)), LintPrivacy); len(fs) != 0 {
		t.Fatalf("family: %+v", fs)
	}
	fs := findingsOf(Lint(doc(`"family", "today"`)), LintPrivacy)
	if len(fs) != 1 || fs[0].Line == 0 || !strings.Contains(fs[0].Message, `"today"`) {
		t.Fatalf("today: %+v", fs)
	}
}

func TestLintDeprecatedKeys(t *testing.T) {
	rep := Lint(lintDoc(`,
  "ai": {"smart_routing": {"enabled": true}},
  "agent_heartbeat": {"alert_queue_path": "memory/alerts/old.json"}`))
	fs := findingsOf(rep, LintDeprecated)
	paths := map[string]int{}
	for _, f := range fs {
		paths[f.Path] = f.Line
	}
	if paths["ai.smart_routing"] != 8 || paths["agent_heartbeat.alert_queue_path"] != 9 {
		t.Fatalf("deprecated findings = %+v", fs)
	}
	// The sink is gone again: a later load logs as before.
	if deprecationSink.Load() != nil {
		t.Fatal("deprecation sink left installed")
	}
}

func TestLintEnvReferences(t *testing.T) {
	t.Setenv("LINT_TEST_SET", "x")
	rep := Lint(lintDoc(`,
  "timezone": "${LINT_TEST_TZ}",
  "mqtt": {"enabled": false, "username": "${LINT_TEST_UNSET}", "password": "${LINT_TEST_SET}", "client_id": "$${LINT_TEST_ESCAPED}"},
  "channels": [{"name": "a", "type": "tui", "enabled": false, "config": {"nested": ["${LINT_TEST_UNSET_2:-fallback}", "${LINT_TEST_UNSET_3}"]}}]`))
	unset := findingsOf(rep, LintEnvUnset)
	if len(unset) != 2 || unset[0].Path != "mqtt.username" || unset[1].Path != "channels[0].config.nested[1]" {
		t.Fatalf("env_unset findings = %+v", unset)
	}
	lit := findingsOf(rep, LintEnvLiteral)
	if len(lit) != 1 || lit[0].Path != "timezone" {
		t.Fatalf("env_literal findings = %+v", lit)
	}
	for _, f := range rep.Findings {
		if strings.Contains(f.Message, "fallback") {
			t.Errorf("finding quotes a value: %+v", f)
		}
	}
}

func TestLintFormatFinding(t *testing.T) {
	rep := Lint(lintDoc(""))
	if fs := findingsOf(rep, LintFormat); len(fs) != 1 || fs[0].Severity != LintInfo {
		t.Fatalf("format findings = %+v", rep.Findings)
	}
	if rep.Errors != 0 || rep.Warnings != 0 {
		t.Fatalf("layout alone must not warn: %+v", rep.Findings)
	}
}

func TestFormatDocument(t *testing.T) {
	in := []byte("\n{\"b\":1.50,\"a\":{\"k\":\"${VAR} \\u00e9 <x>\",\"e\":{},\"l\":[1,\n2]},\n\t\"b\":2e3}  \n\n")
	want := "{\n  \"b\": 1.50,\n  \"a\": {\n    \"k\": \"${VAR} \\u00e9 <x>\",\n    \"e\": {},\n    \"l\": [\n      1,\n      2\n    ]\n  },\n  \"b\": 2e3\n}\n"
	got, err := FormatDocument(in)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("formatted =\n%s\nwant\n%s", got, want)
	}
	again, err := FormatDocument(got)
	if err != nil || string(again) != want {
		t.Fatalf("not idempotent: %v\n%s", err, again)
	}
	_, err = FormatDocument([]byte("{\n  \"a\": 1,\n  \"b\": }\n"))
	se, ok := err.(*SyntaxError)
	if !ok || se.Line != 3 || se.Column != 8 {
		t.Fatalf("syntax error = %#v", err)
	}
}

func TestLocalWithoutLimit(t *testing.T) {
	for url, want := range map[string]bool{
		"http://127.0.0.1:8000/v1": true, "http://192.168.1.20:8000/v1": true, "http://[::1]:1/v1": true,
		"http://100.100.1.2:8000": true, "http://studio.local:8000/v1": true, "http://ollama:11434": true,
		"https://api.example.com/v1": false, "https://203.0.113.9/v1": false, "": false,
	} {
		p := ProviderConfig{BaseURL: url}
		if p.localWithoutLimit() != want {
			t.Errorf("%q: %v, want %v", url, !want, want)
		}
		p.MaxConcurrent = 4
		if p.localWithoutLimit() {
			t.Errorf("%q with a limit is reported", url)
		}
	}
}

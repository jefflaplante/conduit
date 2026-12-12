package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/config"
	"conduit/internal/settings"
)

const lintTestConfig = `{"port": 19999, "data_dir": %q,
 "tools": {"enabled_tools": ["Read"], "max_tool_chains": 25,
  "sandbox": {"workspace_dir": "./workspace", "allowed_paths": ["./workspace"]}}%s}`

func writeLintConfig(t *testing.T, extra string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	body := strings.Replace(lintTestConfig, "%q", `"`+filepath.Join(dir, "data")+`"`, 1)
	body = strings.Replace(body, "%s", extra, 1)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestConfigLintExitStatus(t *testing.T) {
	path := writeLintConfig(t, `, "maintenace": {}`)
	var out bytes.Buffer
	if err := runConfigLint(&out, path, false, false); err != nil {
		t.Fatalf("warnings alone must exit 0: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), path+":3: warning [unknown_key] maintenace") {
		t.Fatalf("output:\n%s", out.String())
	}
	if err := runConfigLint(&out, path, false, true); err == nil {
		t.Fatal("--strict must fail on a warning")
	}

	bad := writeLintConfig(t, `, "port": "x"`)
	out.Reset()
	if err := runConfigLint(&out, bad, true, false); err == nil {
		t.Fatal("an error finding must fail")
	}
	var rep config.LintReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("--json output is not JSON: %v\n%s", err, out.String())
	}
	if rep.Errors == 0 {
		t.Fatalf("report = %+v", rep)
	}
}

func TestConfigLintFileState(t *testing.T) {
	path := writeLintConfig(t, "")
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if err := config.RecordApproved(path, acceptStateDir(path), raw); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := runConfigLint(&out, path, false, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "[file_mode]") || strings.Contains(out.String(), "[unapproved]") {
		t.Fatalf("output:\n%s", out.String())
	}

	// A format-only rewrite makes the file differ from the approved one.
	out.Reset()
	if err := runConfigFmt(&out, path, true, false, ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "config accept") {
		t.Fatalf("fmt --write did not point at config accept:\n%s", out.String())
	}
	out.Reset()
	if err := runConfigLint(&out, path, false, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "[unapproved]") || strings.Contains(out.String(), "[format]") {
		t.Fatalf("output:\n%s", out.String())
	}
}

func TestConfigFmt(t *testing.T) {
	path := writeLintConfig(t, "")
	before, _ := os.ReadFile(path)

	var out bytes.Buffer
	if err := runConfigFmt(&out, path, false, true, ""); err == nil {
		t.Fatal("--check must fail on an unformatted file")
	}
	if out.Len() != 0 {
		t.Fatalf("--check printed: %s", out.String())
	}
	if err := runConfigFmt(&out, path, false, false, ""); err != nil {
		t.Fatal(err)
	}
	want, _ := config.FormatDocument(before)
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("stdout:\n%s", out.String())
	}
	if now, _ := os.ReadFile(path); !bytes.Equal(now, before) {
		t.Fatal("printing changed the file")
	}

	// The agent's shell may not rewrite the config.
	if err := runConfigFmt(&out, path, true, false, "CONDUIT_TOOL_SHELL is set"); err == nil {
		t.Fatal("--write ran from the agent's shell")
	}
	if now, _ := os.ReadFile(path); !bytes.Equal(now, before) {
		t.Fatal("refused write changed the file")
	}

	out.Reset()
	if err := runConfigFmt(&out, path, true, false, ""); err != nil {
		t.Fatal(err)
	}
	if now, _ := os.ReadFile(path); !bytes.Equal(now, want) {
		t.Fatalf("file after --write:\n%s", now)
	}
	if bak, _ := os.ReadFile(path + config.BackupSuffix); !bytes.Equal(bak, before) {
		t.Fatal("backup does not hold the previous content")
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v", st.Mode().Perm())
	}
	if err := runConfigFmt(&out, path, false, true, ""); err != nil {
		t.Fatalf("--check after --write: %v", err)
	}

	// The loaded config is the same before and after.
	a, err := config.Parse(before)
	if err != nil {
		t.Fatal(err)
	}
	b, err := config.Parse(want)
	if err != nil {
		t.Fatal(err)
	}
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	if !bytes.Equal(ja, jb) {
		t.Fatal("formatting changed the loaded config")
	}

	broken := filepath.Join(t.TempDir(), "c.json")
	os.WriteFile(broken, []byte("{\n\"a\": }"), 0o600)
	if err := runConfigFmt(&out, broken, true, false, ""); err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("broken file: %v", err)
	}
}

// A key left in the file that a runtime setting overrides is a warning;
// once the row is dropped, the file's value applies and lint is quiet.
func TestConfigLintRuntimeOverride(t *testing.T) {
	path, _ := newSettingsCLIEnv(t)
	var out bytes.Buffer
	if err := runConfigLint(&out, path, false, false); err != nil {
		t.Fatalf("lint: %v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), lintRuntimeOverride) {
		t.Fatalf("no rows, yet:\n%s", out.String())
	}

	ctx := context.Background()
	env, err := openSettings(path, true)
	if err != nil {
		t.Fatal(err)
	}
	key := []string{"ai", "providers", "alpha", "timeout_seconds"}
	if _, _, err := applySetting(ctx, env, settings.Change{Path: key, Value: 45.0}); err != nil {
		t.Fatal(err)
	}
	env.close()

	out.Reset()
	if err := runConfigLint(&out, path, false, false); err != nil {
		t.Fatalf("a warning must exit 0: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "warning [runtime_override] ai.providers.alpha.timeout_seconds") {
		t.Fatalf("output:\n%s", out.String())
	}
	if err := runConfigLint(&out, path, false, true); err == nil {
		t.Fatal("--strict must fail on the override")
	}

	env, err = openSettings(path, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := applySetting(ctx, env, settings.Change{Path: key, Unset: true}); err != nil {
		t.Fatal(err)
	}
	env.close()
	out.Reset()
	if err := runConfigLint(&out, path, false, false); err != nil || strings.Contains(out.String(), lintRuntimeOverride) {
		t.Fatalf("after unset: %v\n%s", err, out.String())
	}
}

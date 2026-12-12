package configui

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"conduit/internal/config"
)

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func plain(s string) string { return ansiRe.ReplaceAllString(s, "") }

// testConfig is a small valid config file.
const testConfig = `{
  "port": 19999,
  "database": {"path": "gateway.db"},
  "ai": {
    "default_provider": "main",
    "providers": [
      {"name": "main", "type": "anthropic", "api_key": "${TEST_KEY_A}", "model": "model-a"},
      {"name": "other", "type": "openai", "api_key": "literal-secret-value", "model": "model-b"}
    ]
  },
  "agent": {"name": "Acme"},
  "tools": {"enabled_tools": ["Read"], "max_tool_chains": 25},
  "channels": [],
  "logging": {"level": "info"}
}
`

func newFileBackend(t *testing.T) *FileBackend {
	t.Helper()
	t.Setenv("TEST_KEY_A", "value-a")
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(testConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "state")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := config.VerifyApproved(path, state); err != nil {
		t.Fatal(err)
	}
	return &FileBackend{Path: path, StateDir: state}
}

// drive runs a command to completion and feeds its message back.
func drive(t *testing.T, m Model, cmd tea.Cmd) Model {
	t.Helper()
	for i := 0; cmd != nil && (m.busy || m.loading) && i < 10; i++ {
		msg := cmd() // only backend calls; a cursor blink command would sleep
		if _, ok := msg.(Msg); !ok {
			return m // cursor blink and the like
		}
		m, cmd = m.Update(msg)
	}
	return m
}

func keys(t *testing.T, m Model, ks ...string) Model {
	t.Helper()
	for _, k := range ks {
		var msg tea.KeyMsg
		switch k {
		case "enter":
			msg = tea.KeyMsg{Type: tea.KeyEnter}
		case "esc":
			msg = tea.KeyMsg{Type: tea.KeyEsc}
		case "up":
			msg = tea.KeyMsg{Type: tea.KeyUp}
		case "down":
			msg = tea.KeyMsg{Type: tea.KeyDown}
		case "left":
			msg = tea.KeyMsg{Type: tea.KeyLeft}
		case "right":
			msg = tea.KeyMsg{Type: tea.KeyRight}
		case "tab":
			msg = tea.KeyMsg{Type: tea.KeyTab}
		case "ctrl+s":
			msg = tea.KeyMsg{Type: tea.KeyCtrlS}
		case "ctrl+u":
			msg = tea.KeyMsg{Type: tea.KeyCtrlU}
		default:
			msg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}
		}
		var cmd tea.Cmd
		m, cmd = m.Update(msg)
		m = drive(t, m, cmd)
	}
	return m
}

func open(t *testing.T, b Backend, w, h int) Model {
	t.Helper()
	m := New(b, lipgloss.NewRenderer(os.Stderr))
	m, _ = m.Update(tea.WindowSizeMsg{Width: w, Height: h})
	return drive(t, m, m.Init())
}

// find puts the cursor on the field with the given key via search.
func find(t *testing.T, m Model, key string) Model {
	t.Helper()
	m = keys(t, m, "/", "ctrl+u")
	m = keys(t, m, key)
	m = keys(t, m, "enter")
	for i, f := range m.fields() {
		if f.Key() == key {
			m.cur = i
			m.ensureVisible()
			return m
		}
	}
	t.Fatalf("no field %s among %d matches", key, len(m.fields()))
	return m
}

func TestSchemaCoversConfig(t *testing.T) {
	b, _ := json.Marshal(config.Default())
	var eff map[string]interface{}
	_ = json.Unmarshal(b, &eff)
	secs := BuildSchema(eff)
	seen := map[string]bool{}
	total := 0
	for _, s := range secs {
		for _, g := range s.Groups {
			for _, f := range g.Fields {
				if seen[f.Key()] {
					t.Errorf("duplicate field %s", f.Key())
				}
				seen[f.Key()] = true
				total++
			}
		}
	}
	for _, want := range []string{"port", "ai.default_provider", "ai.providers.anthropic.model", "tools.max_tool_chains", "restart_resume", "logging.level", "tool_policy.mode"} {
		if !seen[want] {
			t.Errorf("schema has no %s", want)
		}
	}
	if total < 300 {
		t.Errorf("schema has only %d fields", total)
	}
	if secs[0].Title != "General" {
		t.Errorf("first section is %q", secs[0].Title)
	}
}

func TestSnapshotRedactsLiteralsKeepsReferences(t *testing.T) {
	b := newFileBackend(t)
	s, err := b.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := lookup(s.Raw, []string{"ai", "providers", "main", "api_key"}); v != "${TEST_KEY_A}" {
		t.Errorf("reference shown as %v", v)
	}
	if v, _ := lookup(s.Raw, []string{"ai", "providers", "other", "api_key"}); v != config.RedactedValue {
		t.Errorf("literal secret shown as %v", v)
	}
	all, _ := json.Marshal([]interface{}{s.Raw, s.Effective})
	for _, secret := range []string{"literal-secret-value", "value-a"} {
		if strings.Contains(string(all), secret) {
			t.Errorf("snapshot leaks %q", secret)
		}
	}
}

func TestEditReviewSave(t *testing.T) {
	b := newFileBackend(t)
	m := open(t, b, 140, 40)

	// A number, typed.
	m = find(t, m, "tools.max_tool_chains")
	m = keys(t, m, "enter", "ctrl+u", "40", "enter")
	// A dropdown.
	m = find(t, m, "logging.level")
	m = keys(t, m, "enter")
	if m.mode != modeChoice {
		t.Fatalf("enter on an enum opened mode %v", m.mode)
	}
	if !strings.Contains(plain(m.View()), "warn") {
		t.Errorf("dropdown does not list its choices:\n%s", plain(m.View()))
	}
	m = keys(t, m, "down", "enter") // info → warn
	// A switch.
	m = find(t, m, "debug.verbose_logging")
	m = keys(t, m, " ")
	if len(m.pending) != 3 {
		t.Fatalf("pending = %d, want 3", len(m.pending))
	}

	m = keys(t, m, "esc", "s")
	if m.mode != modeReview || m.reviewErr != nil {
		t.Fatalf("review: mode %v err %v", m.mode, m.reviewErr)
	}
	view := plain(m.View())
	for _, want := range []string{"Review 3 changes", "tools.max_tool_chains", "25", "40", "logging.level", "after restart"} {
		if !strings.Contains(view, want) {
			t.Errorf("review lacks %q:\n%s", want, view)
		}
	}
	m = keys(t, m, "enter")
	if m.Dirty() || m.mode != modeBrowse {
		t.Fatalf("after save: dirty %v mode %v status %q err %v", m.Dirty(), m.mode, m.status, m.reviewErr)
	}

	data, _ := os.ReadFile(b.Path)
	cfg, err := config.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Tools.MaxToolChains != 40 || cfg.Logging.Level != "warn" || !cfg.Debug.VerboseLogging {
		t.Errorf("saved config: chains %d level %q verbose %v", cfg.Tools.MaxToolChains, cfg.Logging.Level, cfg.Debug.VerboseLogging)
	}
	if !strings.Contains(string(data), "literal-secret-value") || !strings.Contains(string(data), "${TEST_KEY_A}") {
		t.Error("saving rewrote a secret")
	}
	if _, err := config.VerifyApproved(b.Path, b.StateDir); err != nil {
		t.Errorf("saved file is not the approved config: %v", err)
	}
}

func TestInvalidValueIsRefusedAtReview(t *testing.T) {
	b := newFileBackend(t)
	before, _ := os.ReadFile(b.Path)
	m := open(t, b, 140, 40)
	m = find(t, m, "port")
	m = keys(t, m, "enter", "ctrl+u", "abc", "enter")
	if m.mode != modeText || m.editErr == "" {
		t.Fatalf("a non-number was accepted: mode %v err %q", m.mode, m.editErr)
	}
	m = keys(t, m, "ctrl+u", "99999999", "enter", "s")
	if m.reviewErr == nil {
		t.Fatalf("an out-of-range port passed review")
	}
	m = keys(t, m, "enter")
	after, _ := os.ReadFile(b.Path)
	if string(before) != string(after) {
		t.Error("a refused change was written")
	}
}

func TestSecretsOnlyAsReferences(t *testing.T) {
	b := newFileBackend(t)
	m := open(t, b, 140, 40)
	m = find(t, m, "ai.providers.other.api_key")
	m = keys(t, m, "enter")
	if m.input.Value() != "" {
		t.Errorf("editor was seeded with %q", m.input.Value())
	}
	m = keys(t, m, "sk-plain", "enter")
	if m.editErr == "" {
		t.Fatal("a literal secret was accepted")
	}
	m = keys(t, m, "ctrl+u", "${OTHER_KEY}", "enter")
	if e := m.pending["ai.providers.other.api_key"]; e == nil || e.value != "${OTHER_KEY}" {
		t.Fatalf("reference not pending: %+v", e)
	}
}

func TestUnapprovedFileCannotBeSaved(t *testing.T) {
	b := newFileBackend(t)
	hand := strings.Replace(testConfig, `"Acme"`, `"Edited"`, 1)
	if err := os.WriteFile(b.Path, []byte(hand), 0o600); err != nil {
		t.Fatal(err)
	}
	m := open(t, b, 140, 40)
	if m.snap.Notice == "" {
		t.Error("no notice for an unapproved file")
	}
	m = find(t, m, "tools.max_tool_chains")
	m = keys(t, m, "enter", "ctrl+u", "30", "enter", "s", "enter")
	if m.reviewErr == nil {
		t.Fatal("saved over unapproved edits")
	}
	data, _ := os.ReadFile(b.Path)
	if string(data) != hand {
		t.Error("file changed")
	}
}

func TestLockedFieldIsNotEditable(t *testing.T) {
	b := newFileBackend(t)
	m := open(t, b, 140, 40)
	m.snap.Locked = func(p []string) string {
		if p[0] == "tool_policy" {
			return "edit it in the file"
		}
		return ""
	}
	m = find(t, m, "tool_policy.mode")
	m = keys(t, m, "enter")
	if m.mode != modeBrowse || !m.statusErr {
		t.Errorf("locked field opened an editor: mode %v", m.mode)
	}
}

func TestBuildPatchJSONObjectDiffs(t *testing.T) {
	raw := map[string]interface{}{"ai": map[string]interface{}{"model_aliases": map[string]interface{}{"a": "1", "b": "2"}}}
	f := &Field{Path: []string{"ai", "model_aliases"}, Kind: KindJSON}
	patch := BuildPatch([]edit{{field: f, value: map[string]interface{}{"a": "1", "c": "3"}}}, raw)
	got, _ := json.Marshal(patch)
	if string(got) != `{"ai":{"model_aliases":{"b":null,"c":"3"}}}` {
		t.Errorf("patch = %s", got)
	}
}

func TestLayoutFitsEveryWidth(t *testing.T) {
	b := newFileBackend(t)
	for _, size := range [][2]int{{80, 24}, {100, 30}, {140, 40}, {200, 50}} {
		m := open(t, b, size[0], size[1])
		for s := range m.sections {
			m.sec, m.cur, m.scroll = s, 0, 0
			m.pane = paneFields
			m.ensureVisible()
			lines := strings.Split(m.View(), "\n")
			if len(lines) > size[1] {
				t.Errorf("%dx%d %s: %d lines", size[0], size[1], m.sections[s].Title, len(lines))
			}
			for _, l := range lines {
				if w := lipgloss.Width(l); w > size[0] {
					t.Errorf("%dx%d %s: line %d wide: %q", size[0], size[1], m.sections[s].Title, w, plain(l))
					break
				}
			}
		}
	}
}

func TestPrintScreens(t *testing.T) {
	if os.Getenv("CONFIGUI_PRINT") == "" {
		t.Skip("set CONFIGUI_PRINT=1 to print screens")
	}
	b := newFileBackend(t)
	m := open(t, b, 140, 38)
	for i, s := range m.sections {
		if s.Key == "ai" {
			m.sec = i
		}
	}
	m = keys(t, m, "enter", "down", "down", "right")
	t.Log("\n" + plain(m.View()))
	m = keys(t, m, "enter")
	t.Log("\n" + plain(m.View()))
}

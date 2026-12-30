package topui

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"

	tea "github.com/charmbracelet/bubbletea"

	"conduit/internal/top"
)

// answer runs what a key asked for and gives the screen the answer.
func answer(t *testing.T, m Model, cmd tea.Cmd) Model {
	t.Helper()
	if cmd == nil {
		t.Fatal("nothing was asked")
	}
	m, _ = m.Update(cmd())
	return m
}

func special(m Model, types ...tea.KeyType) Model {
	for _, k := range types {
		m, _ = m.Update(tea.KeyMsg{Type: k})
	}
	return m
}

func typed(m Model, s string) Model {
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)})
	return m
}

const samplePrompt = "Collect the news of the day and write a short summary of what matters to a person who runs servers for a living.\n\nLeave out sport.\n\t- at most five items"

func jobsScreen(f *fakeSource, down int) Model {
	f.prompt = samplePrompt
	m, _ := press(screen(f, 120, 32), "6")
	for range down {
		m, _ = press(m, "down")
	}
	return m
}

func golden(t *testing.T, name string, m Model) {
	t.Helper()
	got, path := m.draw().text()+"\n", filepath.Join("testdata", name+".txt")
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if want, _ := os.ReadFile(path); got != string(want) {
		t.Errorf("screen changed (run with -update after looking):\n%s", got)
	}
}

func TestJobKeys(t *testing.T) {
	for _, c := range []struct {
		down         int
		keys, action string
	}{
		{1, "o", top.JobPause}, {5, "o", top.JobResume}, {1, "n", top.JobRun}, {0, "xy", top.JobStop}, {1, "dy", top.JobRemove},
	} {
		f := &fakeSource{snap: sample()}
		m, cmd := press(jobsScreen(f, c.down), strings.Split(c.keys, "")...)
		m = answer(t, m, cmd)
		want := f.snap.Jobs[c.down]
		if len(f.asked) != 1 || f.asked[0].Action != c.action || f.asked[0].ID != want.ID || f.asked[0].Rev != want.Rev {
			t.Errorf("%s on %s: asked %+v", c.keys, want.Name, f.asked)
		}
		if m.note == "" || m.noteBad {
			t.Errorf("%s: says %q", c.keys, m.note)
		}
		if gone := len(m.snap.Jobs) == len(f.snap.Jobs)-1; gone != (c.action == top.JobRemove) {
			t.Errorf("%s: %d jobs listed", c.keys, len(m.snap.Jobs))
		}
	}

	f := &fakeSource{snap: sample()}
	for _, c := range []struct {
		down int
		key  string
	}{{1, "x"}, {0, "n"}, {3, "n"}, {3, "m"}} { // not running, running, the system's
		if m, cmd := press(jobsScreen(f, c.down), c.key); cmd != nil || m.jobAsk != nil || m.form != nil || !m.noteBad {
			t.Errorf("%s on job %d was not refused", c.key, c.down)
		}
	}
	m := jobsScreen(f, 1)
	if m, cmd := press(m, "d", "n"); cmd != nil || m.jobAsk != nil || len(f.asked) != 0 {
		t.Error("removed after a no")
	}
	m.o.NoStop = "not from here"
	for _, k := range strings.Split("ermonxd", "") {
		if m, cmd := press(m, k); cmd != nil || m.jobAsk != nil || m.form != nil || m.note != "not from here" {
			t.Errorf("%s is open although nothing may change", k)
		}
	}
}

func TestJobBoxes(t *testing.T) {
	f := &fakeSource{snap: sample()}
	m, cmd := press(jobsScreen(f, 1), "enter")
	m = answer(t, m, cmd)
	golden(t, "job_detail", m)
	m, _ = press(m, "d")
	golden(t, "job_remove", m)
	m, cmd = press(jobsScreen(f, 1), "e")
	golden(t, "job_form_loading", m)
	m = answer(t, m, cmd)
	golden(t, "job_form", m)
	m, cmd = press(jobsScreen(f, 2), "e")
	golden(t, "job_form_fixed", answer(t, m, cmd))
}

func TestJobForm(t *testing.T) {
	f := &fakeSource{snap: sample()}
	m, cmd := press(jobsScreen(f, 1), "r")
	m = answer(t, m, cmd)
	if m.form == nil || m.form.at != fieldSchedule {
		t.Fatal("r does not open the schedule")
	}
	m = special(m, tea.KeyCtrlU)
	m = typed(m, "every 2 hours")
	m = special(m, tea.KeyTab, tea.KeyRight) // the model: fast, then the next known one
	m = special(m, tea.KeyTab, tea.KeyEnd)
	m = typed(m, "\rTwo\tlines ") // a paste
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyCtrlS})
	f.jobErr = errors.New("no provider is known for it")
	m = answer(t, m, cmd)
	r := f.asked[0]
	if r.Name != nil || *r.Schedule != "every 2 hours" || *r.Model != "studio/GLM-Flash" || !strings.Contains(*r.Prompt, "living.\nTwo\tlines \n\nLeave") || r.Rev != "r2" {
		t.Fatalf("asked %+v", r)
	}
	if m.form == nil || !strings.Contains(m.draw().text(), "Not saved: no provider is known for it") {
		t.Fatal("the refusal is not in the form")
	}
	golden(t, "job_form_refused", m)
	m = special(m, tea.KeyEsc)
	if m.form == nil {
		t.Fatal("one Esc threw the changes away")
	}
	f.jobErr = nil
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyCtrlS})
	m = answer(t, m, cmd)
	if m.form != nil || !strings.HasPrefix(m.note, "Saved Job A") {
		t.Errorf("after saving: form %v, %q", m.form != nil, m.note)
	}

	// Nothing changed asks nothing; a fixed field is passed over.
	m, cmd = press(jobsScreen(f, 2), "e")
	m = answer(t, m, cmd)
	if m.form.at != fieldSchedule {
		t.Errorf("starts at %d", m.form.at)
	}
	m = special(m, tea.KeyTab, tea.KeyTab)
	if m.form.at != fieldSchedule {
		t.Errorf("tab went to %d", m.form.at)
	}
	if m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyCtrlS}); cmd != nil || m.form != nil {
		t.Error("asked for no change")
	}
	// An answer that comes after Esc opens nothing.
	m, cmd = press(jobsScreen(f, 1), "e", "esc")
	_ = cmd
	m, _ = m.Update(jobMsg{req: top.JobRequest{ID: "job-a", Action: top.JobGet}, job: f.snap.Jobs[1], form: true})
	if m.form != nil {
		t.Error("the form came back")
	}
}

// Wherever the cursor goes in whatever text, the screen keeps its size and
// up and down reach every line.
func TestJobFormAnyText(t *testing.T) {
	f := &fakeSource{snap: sample()}
	for _, text := range []string{"", "\n\n\n", strings.Repeat("word ", 300), strings.Repeat("x", 500), strings.Repeat("日本 \t✅", 80), samplePrompt} {
		m := jobsScreen(f, 1)
		f.prompt = text
		m, cmd := press(m, "e")
		m = answer(t, m, cmd)
		m = special(m, tea.KeyShiftTab)
		n := len(flow([]rune(text), m.formWidth()))
		for i := range n + 1 {
			m = special(m, tea.KeyDown)
			if at := m.form.at; i < n-1 && at != fieldPrompt {
				t.Fatalf("%.10q: left the prompt after %d of %d lines", text, i, n)
			}
			if i%7 == 0 {
				for j, l := range strings.Split(m.View(), "\n") {
					if lipgloss.Width(l) != 120 {
						t.Fatalf("%.10q: line %d is %d wide", text, j, lipgloss.Width(l))
					}
				}
			}
			if m.form.at != fieldPrompt {
				break
			}
		}
		if m.form.at == fieldPrompt {
			t.Errorf("%.10q: down never leaves the prompt", text)
		}
	}
}

func TestJobTypesTellSchedulerAndModel(t *testing.T) {
	for kind, want := range map[string]struct {
		label, by string
		model     bool
	}{
		top.JobPrompt:  {"model turn", top.ByConduit, true},
		top.JobBuiltin: {"built-in", top.ByConduit, false},
		top.JobShell:   {"cron script", top.ByCrontab, false},
	} {
		var j top.Job
		j.SetKind(kind)
		if l, _ := jobType(j); l != want.label || j.Scheduler != want.by || j.UsesModel != want.model {
			t.Errorf("%s: %q, %s, %v", kind, l, j.Scheduler, j.UsesModel)
		}
	}
}

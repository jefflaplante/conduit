package topui

import (
	"errors"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"conduit/internal/top"
)

// key presses one key and takes in every answer it asks for.
func key(t *testing.T, m Model, k tea.KeyType) Model {
	t.Helper()
	m, cmd := m.Update(tea.KeyMsg{Type: k})
	if cmd == nil {
		return m
	}
	return answer(t, m, cmd)
}

func write(t *testing.T, m Model, s string) Model {
	t.Helper()
	for _, r := range s {
		var cmd tea.Cmd
		if m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}}); cmd != nil {
			m = answer(t, m, cmd)
		}
	}
	return m
}

func newForm(t *testing.T, f *fakeSource) Model {
	t.Helper()
	m, cmd := press(jobsScreen(f, 0), "a")
	return answer(t, m, cmd)
}

func TestNewJob(t *testing.T) {
	f := &fakeSource{snap: sample()}
	jobs := len(f.snap.Jobs)
	m := newForm(t, f)
	if m.form == nil || m.form.loading || m.form.at != fieldName {
		t.Fatalf("no form: %q", m.note)
	}
	// Saved too early, it goes to what is missing.
	m = write(t, m, "Job N")
	m = key(t, m, tea.KeyCtrlS)
	if m.form.at != fieldSchedule || len(f.asked) != 0 {
		t.Fatalf("at %d, asked %d", m.form.at, len(f.asked))
	}
	m.form.err = ""
	golden(t, "job_new_empty", m)
	m = write(t, m, "30 7 1 * 1-")
	golden(t, "job_new_typing", m)
	m = write(t, m, "5")
	golden(t, "job_new_cron", m)

	// To words and back; examples and back to one's own text.
	m = key(t, m, tea.KeyCtrlU)
	m = write(t, m, "weekdays 7:30")
	golden(t, "job_new_words", m)
	for _, want := range []string{"30 7 * * 1-5", "weekdays 7:30"} {
		if m = key(t, m, tea.KeyCtrlT); string(m.form.in[fieldSchedule].r) != want {
			t.Errorf("ctrl+t gave %q, not %q", string(m.form.in[fieldSchedule].r), want)
		}
	}
	m = key(t, m, tea.KeyCtrlN)
	if got := string(m.form.in[fieldSchedule].r); got != exRepeat[0] {
		t.Errorf("example %q", got)
	}
	m = key(t, m, tea.KeyCtrlP)
	if got := string(m.form.in[fieldSchedule].r); got != "weekdays 7:30" {
		t.Errorf("the typed text is gone: %q", got)
	}
	m = key(t, m, tea.KeyCtrlP)
	if j, ok := m.form.known(); !ok || !j.Once {
		t.Errorf("last example: %+v", j)
	}
	m = key(t, m, tea.KeyCtrlT) // as cron it would come every year
	if got := string(m.form.in[fieldSchedule].r); got != "tomorrow 9:00" {
		t.Errorf("a single time became %q", got)
	}

	m = special(m, tea.KeyTab, tea.KeyTab)
	m = write(t, m, "zzz") // chosen, not typed
	m = special(m, tea.KeyRight)
	if m.form.at != fieldTarget || len(m.form.in[fieldTarget].r) != 0 {
		t.Errorf("target %q", string(m.form.in[fieldTarget].r))
	}
	m = special(m, tea.KeyTab)
	m = write(t, m, "Say hello.")
	f.jobErr = errors.New("no answer")
	m = key(t, m, tea.KeyCtrlS)
	if m.form == nil || m.form.err != "no answer" {
		t.Fatal("the refusal is not in the form")
	}
	f.jobErr = nil
	m = key(t, m, tea.KeyCtrlS)
	if m.form != nil || !strings.HasPrefix(m.note, "Created Job N") || len(m.snap.Jobs) != jobs+1 {
		t.Fatalf("form %v, %q, %d jobs", m.form != nil, m.note, len(m.snap.Jobs))
	}
	a, b := f.asked[0], f.asked[1]
	if a.Action != top.JobCreate || a.ID != b.ID || !strings.Contains(m.draw().text(), "Job N") {
		t.Errorf("%+v, then %+v", a, b)
	}
	if j, ok := m.chosenJob(); !ok || j.ID != a.ID {
		t.Errorf("the cursor is on %q", j.Name)
	}
}

// A command for the system's cron: no model, no chat, one line, no single
// time.
func TestNewCronScript(t *testing.T) {
	f := &fakeSource{snap: sample()}
	m := newForm(t, f)
	m = write(t, m, "Backup")
	m = special(m, tea.KeyTab, tea.KeyTab)
	m = write(t, m, "tomorrow 9:00")
	if j, ok := m.form.known(); !ok || !j.Once {
		t.Fatal("a turn may run once")
	}
	m = key(t, special(m, tea.KeyShiftTab), tea.KeyRight)
	if _, ok := m.form.known(); ok || !strings.Contains(m.form.help.err, "run something once") {
		t.Errorf("the schedule was not judged again for the type: %q", m.form.help.err)
	}
	golden(t, "job_new_script_type", m)
	m = key(t, special(m, tea.KeyTab), tea.KeyCtrlU)
	for _, e := range m.form.examples() {
		if e == "tomorrow 9:00" {
			t.Error("a single time is an example")
		}
	}
	m = write(t, m, "daily 3:30")
	m = special(m, tea.KeyTab)
	if m.form.at != fieldPrompt {
		t.Fatalf("tab went to %d", m.form.at)
	}
	m = write(t, m, "/opt/acme/copy > /tmp/copy-$(date +%F).log")
	golden(t, "job_new_script", m)
	m = special(m, tea.KeyEnter) // no second line
	m = key(t, m, tea.KeyCtrlS)
	if m.form != nil || len(f.asked) != 1 {
		t.Fatalf("not saved: %+v", f.asked)
	}
	if a := f.asked[0]; a.Kind != top.JobShell || *a.Model != "" || *a.Target != "" || *a.Prompt != "/opt/acme/copy > /tmp/copy-$(date +%F).log" {
		t.Errorf("%+v", a)
	}
}

func TestBarePercent(t *testing.T) {
	for in, want := range map[string]bool{"date +%F": true, `date +\%F`: false, "%": true, "ls": false} {
		if barePercent([]rune(in)) != want {
			t.Errorf("%q", in)
		}
	}
}

func TestNewJobNotFromTheAgentsShell(t *testing.T) {
	f := &fakeSource{snap: sample()}
	m := jobsScreen(f, 0)
	m.o.NoStop = "not here"
	if m, cmd := press(m, "a"); m.form != nil || cmd != nil || m.note != "not here" {
		t.Error("a form opened")
	}
}

// A late answer about an earlier text says nothing about this one.
func TestScheduleAnswerForOldText(t *testing.T) {
	f := &fakeSource{snap: sample()}
	m := newForm(t, f)
	m = special(m, tea.KeyTab, tea.KeyTab)
	m, first := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("daily 7:3")})
	m, second := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("0")})
	m = answer(t, m, second)
	m = answer(t, m, first)
	if j, ok := m.form.known(); !ok || j.Schedule != "30 7 * * *" {
		t.Errorf("%+v %v", j, ok)
	}
}

func TestNewJobFormFitsAnySize(t *testing.T) {
	f := &fakeSource{snap: sample()}
	for _, text := range []string{"", "* 7 1 * 1", "0 0 7 1 * 1", "1 2 3", "daily 7:30", strings.Repeat("9 ", 90)} {
		m := newForm(t, f)
		m = special(m, tea.KeyTab, tea.KeyTab)
		m = write(t, m, text)
		for _, w := range []int{20, 60, 80, 120} {
			for _, h := range []int{5, 10, 16, 24, 40} {
				n, _ := m.Update(tea.WindowSizeMsg{Width: w, Height: h})
				_ = n.View()
			}
		}
	}
}

package topui

import (
	"errors"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"conduit/internal/top"
)

func failedScreen(f *fakeSource, w, down int) Model {
	m, _ := press(screen(f, w, 32), "9")
	for range down {
		m, _ = press(m, "down")
	}
	return m
}

func TestFailureKeys(t *testing.T) {
	for _, c := range []struct {
		down        int
		key, action string
	}{
		{0, "n", top.FailureRetry}, {1, "n", top.FailureRetry}, {0, "v", top.FailureSeen}, {2, "v", top.FailureOpen}, {0, "r", top.FailureResolved}, {3, "r", top.FailureOpen},
	} {
		f := &fakeSource{snap: sample()}
		m, cmd := press(failedScreen(f, 120, c.down), c.key)
		m = answer(t, m, cmd)
		want := f.snap.Failures[c.down]
		if len(f.failAsks) != 1 || f.failAsks[0].Action != c.action || f.failAsks[0].ID != want.ID || f.failAsks[0].Rev != want.Rev {
			t.Errorf("%s on %s: asked %+v", c.key, want.Name, f.failAsks)
		}
		if m.note == "" || m.noteBad || len(m.snap.Failures) != len(f.snap.Failures) {
			t.Errorf("%s: says %q, %d listed", c.key, m.note, len(m.snap.Failures))
		}
		rank := -1
		for _, x := range m.snap.Failures {
			r := map[string]int{top.FailureOpen: 0, top.FailureSeen: 1, top.FailureResolved: 2}[x.State]
			if r < rank {
				t.Errorf("%s: out of order", c.key)
			}
			rank = r
		}
	}
	f := &fakeSource{snap: sample()}
	for down, key := range map[int]string{2: "n", 1: "e"} { // the system's script, a job that is gone
		if m, cmd := press(failedScreen(f, 120, down), key); cmd != nil || !m.noteBad {
			t.Errorf("%s: %q", key, m.note)
		}
	}
	m, cmd := press(failedScreen(f, 120, 0), "e")
	if m = answer(t, m, cmd); m.form == nil || m.form.job.ID != "job-a" {
		t.Error("the job's form did not open")
	}
	f.failErr = errors.New("this failure has changed")
	m, cmd = press(failedScreen(f, 120, 0), "r")
	if m = answer(t, m, cmd); !m.noteBad || !strings.Contains(m.note, "has changed") {
		t.Errorf("a refusal: %q", m.note)
	}
	m = failedScreen(&fakeSource{snap: sample()}, 120, 0)
	m.o.NoStop = "not here"
	if m, cmd = press(m, "r"); cmd != nil || m.note != "not here" {
		t.Error("changed where nothing may be")
	}
}

func TestFailureNote(t *testing.T) {
	f := &fakeSource{snap: sample()}
	m, cmd := press(failedScreen(f, 120, 2), "w")
	m = answer(t, m, cmd)
	m = typed(m, ", comes Monday")
	golden(t, "failure_note", m)
	m, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = answer(t, m, cmd)
	if last := f.failAsks[len(f.failAsks)-1]; *last.Note != "Bigger disk ordered, comes Monday" || m.noteForm != nil {
		t.Errorf("%+v", last)
	}
	if m, _ = press(m, "w"); m.noteForm == nil {
		t.Fatal("no form")
	}
	if m = special(m, tea.KeyEsc); m.noteForm != nil {
		t.Error("Esc keeps the form")
	}
}

func TestFailedScreens(t *testing.T) {
	f := &fakeSource{snap: sample()}
	golden(t, "failed_120", failedScreen(f, 120, 0))
	golden(t, "failed_80", failedScreen(f, 80, 0))
	m, cmd := press(failedScreen(f, 120, 0), "enter")
	golden(t, "failure_box", answer(t, m, cmd))
	f.snap.Failures = nil
	golden(t, "failed_none", failedScreen(f, 120, 0))
}

// An open box follows its failure when that happens again.
func TestFailureBoxFollows(t *testing.T) {
	f := &fakeSource{snap: sample()}
	m, cmd := press(failedScreen(f, 120, 0), "enter")
	m = answer(t, m, cmd)
	f.snap.Failures = append([]top.JobFailure(nil), f.snap.Failures...)
	f.snap.Failures[0].Rev, f.snap.Failures[0].Count = "f9", 3
	m.snap = f.snap
	m = answer(t, m, m.followFailure())
	if m.failure.Count != 3 || m.followFailure() != nil {
		t.Errorf("%+v", m.failure)
	}
}

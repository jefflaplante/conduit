package topui

import (
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"

	"conduit/internal/scheduler"
	"conduit/internal/top"
)

var update = flag.Bool("update", false, "rewrite the golden screens")

func TestMain(m *testing.M) {
	time.Local = time.UTC // the screens show clock times
	os.Exit(m.Run())
}

type fakeSource struct {
	snap     top.Snapshot
	err      error
	stopped  []string
	stopErr  error
	asked    []top.JobRequest
	jobErr   error
	failAsks []top.FailureRequest
	failErr  error
	prompt   string

	skillAsks []top.SkillRequest
	fixes     []top.FixRequest
	onFix     func(top.FixRequest) (top.FixResult, error)
	onSkill   func(top.SkillRequest) ([]top.Skill, error)

	fileAsks []top.FileRequest
	onFile   func(top.FileRequest) ([]top.File, error)
	aiAsks   []top.AIRequest
	onAI     func(top.AIRequest) ([]top.AIEntry, error)
}

func (f *fakeSource) Snapshot(context.Context) (top.Snapshot, error) { return f.snap, f.err }
func (f *fakeSource) Stop(_ context.Context, s, t string) (int, error) {
	f.stopped = append(f.stopped, s+"/"+t)
	return 1, f.stopErr
}

func (f *fakeSource) Failure(_ context.Context, r top.FailureRequest) (top.JobFailure, error) {
	f.failAsks = append(f.failAsks, r)
	for _, v := range f.snap.Failures {
		if v.ID != r.ID || f.failErr != nil {
			continue
		}
		switch r.Action {
		case top.FailureOpen, top.FailureSeen, top.FailureResolved:
			v.State, v.Rev = r.Action, "new"
		case top.FailureNote:
			v.Note, v.Rev = *r.Note, "new"
		}
		return v, nil
	}
	if f.failErr == nil {
		f.failErr = errors.New("gone")
	}
	return top.JobFailure{}, f.failErr
}

func (f *fakeSource) Job(_ context.Context, r top.JobRequest) (top.Job, error) {
	switch r.Action {
	case top.JobNew:
		return top.Job{Enabled: true, Target: "123456789", Targets: []string{"123456789"}}, nil
	case top.JobCheck:
		return check(*r.Schedule, r.Kind)
	case top.JobGet:
	default:
		f.asked = append(f.asked, r)
	}
	if r.Action == top.JobCreate {
		j, err := check(*r.Schedule, r.Kind)
		if err == nil {
			err = f.jobErr
		}
		j.ID, j.Name, j.Rev, j.Enabled, j.Target, j.Prompt = r.ID, *r.Name, "new", true, *r.Target, *r.Prompt
		j.SetKind(r.Kind)
		return j, err
	}
	for _, j := range f.snap.Jobs {
		if j.ID == r.ID {
			if r.Action == top.JobGet {
				j.Prompt, j.Clipped = f.prompt, false
			}
			return j, f.jobErr
		}
	}
	return top.Job{}, errors.New("no such job")
}

func (f *fakeSource) File(_ context.Context, r top.FileRequest) ([]top.File, error) {
	f.fileAsks = append(f.fileAsks, r)
	if f.onFile != nil {
		return f.onFile(r)
	}
	return sampleFiles(), nil
}

func (f *fakeSource) Fix(_ context.Context, r top.FixRequest) (top.FixResult, error) {
	f.fixes = append(f.fixes, r)
	if f.onFix != nil {
		return f.onFix(r)
	}
	return top.FixResult{Label: "Connect again", State: top.FixDone, Text: "It is online.", At: sampleNow}, nil
}

func (f *fakeSource) Skill(_ context.Context, r top.SkillRequest) ([]top.Skill, error) {
	f.skillAsks = append(f.skillAsks, r)
	if f.onSkill != nil {
		return f.onSkill(r)
	}
	return sampleSkills(), nil
}

func (f *fakeSource) AI(_ context.Context, r top.AIRequest) ([]top.AIEntry, error) {
	f.aiAsks = append(f.aiAsks, r)
	if f.onAI != nil {
		return f.onAI(r)
	}
	return sampleAI(), nil
}

// check answers as the gateway does.
func check(text, kind string) (top.Job, error) {
	t := scheduler.JobTypeGo
	if kind == top.JobShell {
		t = scheduler.JobTypeSystem
	}
	s, once, err := scheduler.NewSchedule(text, t, sampleNow)
	if err != nil {
		return top.Job{}, err
	}
	j := scheduler.Job{Type: t, Schedule: s, OneShot: once}
	v := top.Job{Schedule: s, When: j.Words(), Edit: j.EditText(sampleNow), Once: once, PerDay: 1}
	for at := j.NextAfter(sampleNow); len(v.Upcoming) < 5 && !at.IsZero(); at = j.NextAfter(at) {
		v.Upcoming = append(v.Upcoming, at)
		if once {
			break
		}
	}
	if len(v.Upcoming) > 0 {
		v.Next = &v.Upcoming[0]
	}
	return v, nil
}

func screen(f *fakeSource, w, h int) Model {
	m := New(f, nil, Options{})
	m.now = func() time.Time { return sampleNow }
	m, _ = m.Update(tea.WindowSizeMsg{Width: w, Height: h})
	m, _ = m.Update(snapMsg{f.snap, f.err})
	return m
}

func press(m Model, keys ...string) (Model, tea.Cmd) {
	var cmd tea.Cmd
	for _, k := range keys {
		msg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}
		switch k {
		case "enter":
			msg = tea.KeyMsg{Type: tea.KeyEnter}
		case "esc":
			msg = tea.KeyMsg{Type: tea.KeyEsc}
		case "down":
			msg = tea.KeyMsg{Type: tea.KeyDown}
		case "end":
			msg = tea.KeyMsg{Type: tea.KeyEnd}
		}
		m, cmd = m.Update(msg)
	}
	return m, cmd
}

func TestScreens(t *testing.T) {
	bare := top.Snapshot{Time: sampleNow, Gateway: top.Gateway{Version: "dev"}} // nothing known, not Linux
	limited := sample()
	limited.Servers[0].Limited, limited.Servers[0].Requests = true, nil
	for _, c := range []struct {
		name string
		s    top.Snapshot
		w, h int
		keys []string
	}{
		{"turns", sample(), 120, 32, nil},
		{"turns_narrow", sample(), 80, 24, nil},
		{"turns_small", sample(), 60, 14, []string{"end"}},
		{"turns_huge", sample(), 200, 50, nil},
		{"turns_sorted", sample(), 120, 32, []string{"s"}},
		{"processes", sample(), 120, 32, []string{"2"}},
		{"processes_narrow", sample(), 80, 24, []string{"2"}},
		{"models", sample(), 120, 36, []string{"3"}},
		{"models_limited", limited, 120, 36, []string{"3"}},
		{"plugins", sample(), 120, 32, []string{"4"}},
		{"services", sample(), 120, 32, []string{"5"}},
		{"services_narrow", sample(), 80, 24, []string{"5"}},
		{"service_detail", sample(), 120, 32, []string{"5", "enter"}},
		{"service_detail_small", sample(), 60, 14, []string{"5", "enter", "down"}},
		{"service_ask", sample(), 120, 32, []string{"5", "f"}},
		{"plugin_detail", sample(), 120, 32, []string{"4", "end", "enter"}},
		{"detail", sample(), 120, 32, []string{"enter"}},
		{"stop", sample(), 120, 32, []string{"enter", "x"}},
		{"stop_narrow", sample(), 80, 24, []string{"x"}},
		{"help", sample(), 120, 32, []string{"?"}},
		{"jobs", sample(), 120, 32, []string{"6"}},
		{"jobs_narrow", sample(), 80, 24, []string{"6", "down"}},
		{"jobs_small", sample(), 60, 14, []string{"6"}},
		{"jobs_wide", sample(), 160, 32, []string{"6"}},
		{"files", sample(), 120, 32, []string{"7"}},
		{"files_small", sample(), 60, 14, []string{"7"}},
		{"ai", sample(), 120, 32, []string{"8"}},
		{"ai_narrow", sample(), 80, 24, []string{"8"}},
		{"skills", sample(), 120, 32, []string{"0"}},
		{"skills_narrow", sample(), 80, 24, []string{"0"}},
		{"bare", bare, 120, 32, nil},
		{"bare_models", bare, 120, 32, []string{"3"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, _ := press(screen(&fakeSource{snap: c.s}, c.w, c.h), c.keys...)
			if m.view == viewFiles || m.view == viewAI || m.view == viewSkills {
				m = settle(m, m.askNow())
			}
			got := m.draw().text() + "\n"
			path := filepath.Join("testdata", c.name+".txt")
			if *update {
				if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, _ := os.ReadFile(path)
			if got != string(want) {
				t.Errorf("screen changed (run with -update after looking):\n%s", got)
			}
		})
	}
}

// Every view at every size draws exactly the screen: no line is wider or
// missing, whatever the text in it.
func TestViewFitsAnySize(t *testing.T) {
	r := lipgloss.NewRenderer(io.Discard)
	r.SetColorProfile(termenv.ANSI256)
	for _, w := range []int{1, 20, 60, 79, 80, 109, 110, 133, 200} {
		for _, h := range []int{1, 5, 14, 21, 24, 28, 32, 50} {
			for _, k := range []string{"1", "2", "3", "4", "5", "6"} {
				m := screen(&fakeSource{snap: sample()}, w, h)
				m.p.r = r
				for _, extra := range [][]string{{k}, {k, "enter"}, {"1", "x"}, {"?"}, {"6", "x"}, {"6", "d"}, {"6", "/", "J"}, {"5", "f"}, {"4", "end", "enter", "end"}} {
					m2, _ := press(m, extra...)
					lines := strings.Split(m2.View(), "\n")
					if len(lines) != h {
						t.Fatalf("%dx%d %v: %d lines", w, h, extra, len(lines))
					}
					for i, l := range lines {
						if lw := lipgloss.Width(l); lw != w {
							t.Fatalf("%dx%d %v: line %d is %d wide", w, h, extra, i, lw)
						}
					}
				}
			}
		}
	}
}

func TestStopAsksAndNamesTheTurn(t *testing.T) {
	f := &fakeSource{snap: sample()}
	m := screen(f, 120, 32)
	m, _ = press(m, "x", "n")
	if len(f.stopped) != 0 || m.stop != nil {
		t.Fatal("n did not keep it running")
	}
	m, _ = press(m, "x")
	if m.stop == nil || m.stop.subs != 1 || m.stop.queued != 1 {
		t.Fatalf("asked: %+v", m.stop)
	}
	// While the question stands, another turn takes the session: the stop
	// still names the one that was shown.
	next := sample()
	next.Turns[0].ID = "later"
	m, _ = m.Update(snapMsg{next, nil})
	m, cmd := press(m, "y")
	m, _ = m.Update(cmd())
	if len(f.stopped) != 1 || f.stopped[0] != "s1/t1" {
		t.Fatalf("stopped %v", f.stopped)
	}
	if !strings.Contains(m.draw().text(), "Stopped Main and 1 sub-agent.") {
		t.Error("no word of it")
	}

	f.stopErr = errors.New("that turn is not running any more")
	m, cmd = press(m, "x", "y")
	m, _ = m.Update(cmd())
	if !strings.Contains(m.draw().text(), "Not stopped: that turn is not running any more") {
		t.Error("the refusal is not shown")
	}

	// From a process of a turn, and not from the gateway's own.
	m, _ = press(m, "2", "x")
	if m.stop != nil {
		t.Error("asked to stop the gateway's process")
	}
	m, _ = press(m, "down", "x")
	if m.stop == nil || m.stop.turn != "t5" {
		t.Errorf("from a process: %+v", m.stop)
	}

	m = screen(f, 120, 32)
	m.o.NoStop = "not from here"
	m, _ = press(m, "x")
	if m.stop != nil || !strings.Contains(m.draw().text(), "not from here") {
		t.Error("asked although it may not")
	}
}

func TestSelectionStaysOnItsRow(t *testing.T) {
	f := &fakeSource{snap: sample()}
	m := screen(f, 120, 32)
	m, _ = press(m, "down", "down")
	at := func() string { r, _, _ := m.selected(); return r.id }
	if at() != "t7" && at() != "t3" {
		t.Fatalf("at %s", at())
	}
	was := at()
	s := sample()
	s.Turns = append([]top.Turn{{ID: "new", Session: "n", Name: "New", State: top.StateBusy}}, s.Turns...)
	m, _ = m.Update(snapMsg{s, nil})
	if at() != was {
		t.Errorf("moved from %s to %s", was, at())
	}
	s.Turns = nil
	m, _ = m.Update(snapMsg{s, nil})
	if at() == "" {
		t.Error("nothing chosen once the row is gone")
	}
}

func TestPauseLossAndFilter(t *testing.T) {
	f := &fakeSource{snap: sample()}
	m := screen(f, 120, 32)
	m, _ = press(m, "p")
	if _, cmd := m.Update(tickMsg{m.round}); cmd != nil {
		t.Error("asks while paused")
	}
	other := sample()
	other.Gateway.Version = "other"
	if m2, _ := m.Update(snapMsg{other, nil}); m2.snap.Gateway.Version == "other" {
		t.Error("a paused screen changed")
	}
	m, cmd := press(m, "p")
	if cmd == nil {
		t.Error("does not ask again")
	}
	m, cmd = m.Update(snapMsg{err: errors.New("gone")})
	if cmd == nil || !strings.Contains(m.draw().text(), "no answer for") || len(m.snap.Turns) == 0 {
		t.Error("the last figures must stay, marked, and the asking go on")
	}
	m, _ = press(m, "/", "p", "o", "r", "c", "h", "enter")
	if rows := m.rows(); len(rows) != 1 || rows[0].id != "t3" {
		t.Errorf("filter: %d rows", len(rows))
	}
	m, _ = press(m, "esc")
	if m.filter != "" || m.done {
		t.Error("Esc clears the filter first")
	}
	m, _ = press(m, "q")
	if !m.Done() {
		t.Error("q does not leave")
	}
}

func TestFormat(t *testing.T) {
	for v, want := range map[uint64]string{0: "0B", 900: "900B", 2 * mib: "2.0M", 214 * mib: "214M", 1000 * mib: "1.0G", 16 * gib: "16G"} {
		if got := size(v); got != want {
			t.Errorf("size(%d) = %s, want %s", v, got, want)
		}
	}
	for v, want := range map[int]string{0: "0", 999: "999", 1120: "1,120", 38100: "38.1k", 470_000: "470k", 5_200_000: "5.2M", 999_600: "1.0M"} {
		if got := count(v); got != want {
			t.Errorf("count(%d) = %s, want %s", v, got, want)
		}
	}
	for v, want := range map[float64]string{19: "0:19", 3723: "1:02:03", 3*86400 + 4*3600 + 12*60: "3d 04:12"} {
		if got := clock(v); got != want {
			t.Errorf("clock(%v) = %s, want %s", v, got, want)
		}
	}
}

func BenchmarkView(b *testing.B) {
	m := screen(&fakeSource{snap: sample()}, 120, 32)
	for b.Loop() {
		_ = m.View()
	}
}

package taskrun

import (
	"strings"
	"testing"
)

func TestTasks_NextStartsWhenOneEnds(t *testing.T) {
	r := New(nil, "")
	if err := r.SetTasks([]Task{{Text: "read"}, {Text: "change"}, {Text: "test"}}); err != nil {
		t.Fatal(err)
	}
	if err := r.SetStatus(1, Done, ""); err != nil {
		t.Fatal(err)
	}
	if got, want := RenderTasks(r.Snapshot().Tasks), "1. [x] read\n2. [>] change\n3. [ ] test"; got != want {
		t.Errorf("got %q want %q", got, want)
	}
	if err := r.SetStatus(2, Blocked, ""); err == nil {
		t.Error("blocked without a note must be refused")
	}
	if err := r.SetStatus(9, Done, ""); err == nil {
		t.Error("an unknown task must be refused")
	}
}

func TestSave_CarriesOpenTasksAndRecord(t *testing.T) {
	r := New(nil, "")
	_ = r.SetTasks([]Task{{Text: "a"}, {Text: "b"}})
	r.AddStep(Step{Tool: "Edit", Summary: "path=x.go", OK: true})
	r.AddFile("x.go")
	next := Load(r.Save(true))
	work := next.OpenWork()
	for _, want := range []string{"1. [>] a", "Files changed: x.go", "Edit path=x.go ok"} {
		if !strings.Contains(work, want) {
			t.Errorf("%q missing from %q", want, work)
		}
	}
	// A turn that did no work and was cut off keeps the record.
	if again := Load(next.Save(true)).OpenWork(); !strings.Contains(again, "x.go") {
		t.Errorf("record lost: %q", again)
	}
	// A completed one drops it, and the list goes once nobody touches it.
	saved := next.Save(false)
	if strings.Contains(saved, "x.go") || !strings.Contains(saved, `"a"`) {
		t.Errorf("saved %s", saved)
	}
	for i := 0; i < maxIdleTurns; i++ {
		saved = Load(saved).Save(false)
	}
	if saved != "" {
		t.Errorf("list still carried: %s", saved)
	}
}

func TestNilRun(t *testing.T) {
	var r *Run
	r.AddStep(Step{})
	r.SetRound(1, 2)
	r.Begin("x")
	if r.OpenWork() != "" || r.Save(true) != "" || r.Touched() || r.SetTasks(nil) == nil {
		t.Error("a nil run must do nothing")
	}
}

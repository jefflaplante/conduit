package topui

import (
	"errors"
	"strings"
	"testing"

	"conduit/internal/top"
)

// A fix without a question runs at once, one with a question after y; each
// names the row and the fix, and the row shows how it went.
func TestFixes(t *testing.T) {
	f := &fakeSource{snap: sample()}
	m := screen(f, 120, 32)
	m, cmd := press(m, "4", "end", "f")
	if s := m.draw().text(); !strings.Contains(s, "radar: Load the plugins again…") {
		t.Fatalf("not shown as running:\n%s", s)
	}
	if _, again := press(m, "f"); again != nil {
		t.Fatal("a second one started beside it")
	}
	m, _ = m.Update(cmd())
	if len(f.fixes) != 1 || f.fixes[0] != (top.FixRequest{Kind: top.KindPlugin, Name: "radar", Fix: "reload"}) {
		t.Fatalf("asked %+v", f.fixes)
	}
	if l := m.snap.Plugins[3].Last; l == nil || l.State != top.FixDone {
		t.Fatalf("last %+v", l)
	}
	if f.snap.Plugins[3].Last.State != top.FixFailed {
		t.Fatal("the source's snapshot was written to")
	}

	m, _ = press(m, "enter", "2")
	if m.fixAsk == nil {
		t.Fatal("no question")
	}
	m, _ = press(m, "n")
	if m.fixAsk != nil || len(f.fixes) != 1 {
		t.Fatal("n did it")
	}
	m, cmd = press(m, "2", "y")
	f.onFix = func(top.FixRequest) (top.FixResult, error) {
		return top.FixResult{}, errors.New("that is not offered any more")
	}
	m, _ = m.Update(cmd())
	if len(f.fixes) != 2 || f.fixes[1].Fix != "disable" || !m.noteBad || !strings.Contains(m.note, "not offered") {
		t.Fatalf("%+v %q", f.fixes, m.note)
	}
	// 3 is not there.
	if m, cmd = press(m, "3"); cmd != nil && m.fixAsk != nil || m.view != viewPlugins {
		t.Fatal("a key without a fix did something")
	}
}

// f leaves a row that is well alone; its fixes are in the box.
func TestFOnlyHelps(t *testing.T) {
	f := &fakeSource{snap: sample()}
	m, cmd := press(screen(f, 120, 32), "5", "end", "f")
	if cmd != nil && len(f.fixes) > 0 || !strings.Contains(m.note, "Nothing is wrong") {
		t.Fatalf("%+v %q", f.fixes, m.note)
	}
	_, cmd = press(m, "enter", "1")
	cmd()
	if len(f.fixes) != 1 || f.fixes[0].Fix != "reindex" {
		t.Fatalf("%+v", f.fixes)
	}
}

func TestFixesRefusedWhereNothingMayChange(t *testing.T) {
	f := &fakeSource{snap: sample()}
	m := screen(f, 120, 32)
	m.o.NoStop = "not from here"
	m, _ = press(m, "5", "f")
	if m.fixAsk != nil || m.note != "not from here" {
		t.Fatalf("%+v %q", m.fixAsk, m.note)
	}
}

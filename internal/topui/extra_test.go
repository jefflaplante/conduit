package topui

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"conduit/internal/top"
)

func sampleFiles() []top.File {
	at := func(d time.Duration) *time.Time { t := sampleNow.Add(-d); return &t }
	return []top.File{
		{Name: "SOUL.md", Use: "every conversation, also with household members", Size: 5200, Changed: at(50 * time.Hour)},
		{Name: "USER.md", Use: "every conversation of yours", Size: 900, Changed: at(3 * time.Hour)},
		{Name: "TOOLS.md", Use: "every conversation of yours", Missing: true},
		{Name: "MEMORY.md", Use: "your conversations outside group chats", Size: 700000, Changed: at(time.Minute), Problem: "it is longer than 512 KiB: edit it on the host"},
	}
}

func sampleAI() []top.AIEntry {
	return []top.AIEntry{
		{Kind: "provider", Name: "studio", Type: "openai", Model: "glm-5.3-flash", Address: "http://127.0.0.1:8000/v1", Key: "${STUDIO_KEY}", Limit: 4, Default: true, Rev: "r1"},
		{Kind: "provider", Name: "acme", Type: "openai", Model: "acme-large", Address: "https://api.example.com/v1", Key: "${ACME_KEY}", Problem: "ACME_KEY is not set in the gateway's environment", Rev: "r2"},
		{Kind: "provider", Name: "spare", Type: "anthropic", Model: "claude-sonnet-5-6", Key: "sign-in", Off: true, Rev: "r3"},
		{Kind: "provider", Name: "new", Type: "ollama", Model: "tiny", Pending: true, Rev: "r4"},
		{Kind: "alias", Name: "fast", Model: "studio/glm-5.3-flash", Type: "studio", Rev: "a1"},
		{Kind: "alias", Name: "haiku", Model: "claude-haiku-4-5-20251001", Type: "spare", BuiltIn: true, Off: true, Rev: "a2"},
	}
}

func (m Model) askNow() tea.Cmd {
	if m.view == viewFiles {
		return m.askFile(top.FileRequest{Action: top.EditList})
	}
	if m.view == viewSkills {
		return m.askSkill(top.SkillRequest{Action: top.EditList}, "")
	}
	return m.askAI(top.AIRequest{Action: top.EditList})
}

// settle runs the commands that ask for files and entries, and what they
// lead to; ticks are left out.
func settle(m Model, cmd tea.Cmd) Model {
	if cmd == nil {
		return m
	}
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		for _, c := range msg {
			m = settle(m, c)
		}
	case filesMsg, aiMsg, skillMsg:
		next, c := m.Update(msg)
		m = settle(next, c)
	}
	return m
}

func typeKeys(m Model, keys ...any) Model {
	for _, k := range keys {
		msg, ok := k.(tea.KeyMsg)
		if !ok {
			if t, special := k.(tea.KeyType); special {
				msg = tea.KeyMsg{Type: t}
			} else {
				msg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k.(string))}
			}
		}
		next, cmd := m.Update(msg)
		m = settle(next, cmd)
	}
	return m
}

func ids(m Model) (out []string) {
	for _, r := range m.rows() {
		if r.divider == "" {
			out = append(out, r.id)
		}
	}
	return
}

// Every column of every view can be sorted by, both ways, and the header
// says which.
func TestEveryColumnSorts(t *testing.T) {
	for view := range viewCount {
		for _, w := range []int{60, 80, 120, 160} {
			m := typeKeys(screen(&fakeSource{snap: sample()}, w, 32), string(rune('0'+(view+1)%10)))
			own := ids(m)
			cols, _ := m.cols()
			for _, c := range cols {
				m = typeKeys(m, "s")
				if m.lists[view].by == "" && w < 120 {
					break // the rest is past the right edge
				}
				if m.lists[view].by != c.title {
					t.Fatalf("view %d at %d: sorted by %q, want %q", view, w, m.lists[view].by, c.title)
				}
				a := ids(m)
				down := strings.Contains(m.draw().text(), "▼")
				m = typeKeys(m, "S")
				if strings.Contains(m.draw().text(), "▼") == down {
					t.Errorf("view %d, %s: S does not turn the arrow", view, c.title)
				}
				slices.Sort(a)
				b := ids(m)
				slices.Sort(b)
				if !slices.Equal(a, b) {
					t.Errorf("view %d, %s: rows were lost", view, c.title)
				}
			}
			m = typeKeys(m, "t")
			if !slices.Equal(ids(m), own) {
				t.Errorf("view %d at %d: the list's own order does not come back", view, w)
			}
		}
	}
}

func TestSortOrders(t *testing.T) {
	sortBy := func(m Model, title string) Model {
		for range 20 {
			if m = typeKeys(m, "s"); m.lists[m.view].by == title {
				return m
			}
		}
		t.Fatalf("no column %s", title)
		return m
	}
	m := typeKeys(screen(&fakeSource{snap: sample()}, 160, 32), "6")
	name := func(m Model) (out []string) {
		for _, r := range m.rows() {
			out = append(out, r.cells[0].s)
		}
		return
	}
	by := sortBy(m, "JOB")
	if got := name(by); !slices.IsSortedFunc(got, func(a, b string) int { return strings.Compare(strings.ToLower(a), strings.ToLower(b)) }) {
		t.Errorf("by name: %v", got)
	}
	next := func(m Model) (out []time.Time) {
		for _, r := range m.rows() {
			for _, j := range m.snap.Jobs {
				if j.ID == r.id && j.Next != nil {
					out = append(out, *j.Next)
				} else if j.ID == r.id {
					out = append(out, time.Time{})
				}
			}
		}
		return
	}
	at := next(sortBy(m, "NEXT"))
	n := len(at)
	if !at[n-1].IsZero() || !slices.IsSortedFunc(at[:n-1], time.Time.Compare) {
		t.Errorf("by next: %v", at)
	}
	at = next(typeKeys(sortBy(m, "NEXT"), "S"))
	if !at[n-1].IsZero() || !at[0].After(at[n-2]) {
		t.Errorf("by next, turned: what has no next run must stay last: %v", at)
	}
	// Providers and aliases are sorted apart.
	a := typeKeys(screen(&fakeSource{snap: sample()}, 120, 32), "8", "s")
	if got := ids(a); !slices.Equal(got, []string{"provider/acme", "provider/new", "provider/spare", "provider/studio", "alias/fast", "alias/haiku"}) {
		t.Errorf("AI by name: %v", got)
	}
}

func TestCoreFileEditing(t *testing.T) {
	text := "# Soul\n\nBe kind.\n"
	rev, conflict := "v1", false
	f := &fakeSource{snap: sample()}
	f.onFile = func(r top.FileRequest) ([]top.File, error) {
		switch r.Action {
		case top.EditGet:
			if r.Name == "TOOLS.md" {
				return []top.File{{Name: r.Name, Missing: true}}, nil
			}
			return []top.File{{Name: r.Name, Text: text, Rev: rev, Use: "every conversation"}}, nil
		case top.EditSave:
			if conflict {
				conflict = false
				return []top.File{{Name: r.Name, Rev: "v9", Conflict: true}}, nil
			}
			return []top.File{{Name: r.Name, Text: r.Text, Rev: "v2", Use: "every conversation"}}, nil
		}
		return sampleFiles(), nil
	}
	last := func() top.FileRequest {
		for i := len(f.fileAsks) - 1; i >= 0; i-- {
			if f.fileAsks[i].Action == top.EditSave {
				return f.fileAsks[i]
			}
		}
		return top.FileRequest{}
	}
	m := typeKeys(screen(f, 100, 30), "7", tea.KeyEnter)
	if s := m.draw().text(); m.file == nil || !strings.Contains(s, "Be kind.") {
		t.Fatalf("not open:\n%s", s)
	}
	m = typeKeys(m, "x", "y") // reading: letters change nothing
	m = typeKeys(m, "e", tea.KeyDown, tea.KeyDown, "So", " ", tea.KeyBackspace, ": ")
	if got := string(m.file.in.r); got != "# Soul\n\nSo: Be kind.\n" {
		t.Fatalf("text %q", got)
	}
	m = typeKeys(m, tea.KeyCtrlZ, tea.KeyCtrlZ, tea.KeyCtrlZ, tea.KeyCtrlZ, tea.KeyCtrlZ)
	if string(m.file.in.r) != text {
		t.Errorf("undone to %q", string(m.file.in.r))
	}
	m = typeKeys(m, "X", tea.KeyEsc)
	if m.file == nil || !m.file.leaving {
		t.Fatal("one Esc threw the change away")
	}
	conflict = true
	m = typeKeys(m, tea.KeyCtrlS)
	if m.file == nil || !m.file.editing || !strings.Contains(m.draw().text(), "has changed since you opened it") || last().Rev != "v1" {
		t.Fatalf("conflict: %+v", last())
	}
	m = typeKeys(m, tea.KeyCtrlS)
	if r := last(); r.Rev != "v9" || !strings.Contains(r.Text, "X") || m.file.editing || !strings.Contains(m.draw().text(), "Saved SOUL.md") {
		t.Errorf("second save: %+v\n%s", r, m.draw().text())
	}
	m = typeKeys(m, tea.KeyEsc)
	if m.file != nil || m.done {
		t.Error("Esc must close the file and nothing more")
	}
	// A missing file is written, not read.
	m = typeKeys(m, tea.KeyDown, tea.KeyDown, tea.KeyEnter)
	if m.file != nil {
		t.Error("a missing file opened for reading")
	}
	m = typeKeys(m, "e", "hello", tea.KeyCtrlS)
	if r := last(); r.Name != "TOOLS.md" || r.Text != "hello" || r.Rev != "" {
		t.Errorf("new file: %+v", r)
	}

	m = New(f, nil, Options{NoStop: "not here"})
	m, _ = m.Update(snapMsg{f.snap, nil})
	n := len(f.fileAsks)
	m = typeKeys(m, "7", tea.KeyEnter, "e")
	if m.file == nil || m.file.editing || last().Text != "hello" || len(f.fileAsks) == n {
		t.Error("where nothing may be changed a file can still be read, and only that")
	}
}

func TestAIEditing(t *testing.T) {
	f := &fakeSource{snap: sample()}
	fields := []top.AIField{{Key: "name", Label: "Name", Value: "studio", Fixed: true}, {Key: "base_url", Label: "Address", Value: "http://a"},
		{Key: "routable", Label: "In use", Value: "yes", Choices: []string{"yes", "no"}, Only: true}}
	var fail error
	f.onAI = func(r top.AIRequest) ([]top.AIEntry, error) {
		switch r.Action {
		case top.EditGet:
			return []top.AIEntry{{Kind: r.Kind, Name: r.Name, Rev: "r1", Fields: fields}}, nil
		case top.EditNew:
			return []top.AIEntry{{Kind: r.Kind, Fields: []top.AIField{{Key: "name", Label: "Alias"}, {Key: "model", Label: "Stands for", Choices: []string{"studio/a", "studio/b"}}}}}, nil
		case top.EditSave, top.EditRemove:
			if fail != nil {
				return nil, fail
			}
			n := r.Name
			if r.New {
				n = r.Values["name"]
			}
			return []top.AIEntry{{Kind: r.Kind, Name: n, Rev: "r9", Note: "In use from now on."}}, nil
		}
		return sampleAI(), nil
	}
	writes := func() (out []top.AIRequest) {
		for _, r := range f.aiAsks {
			if r.Action == top.EditSave || r.Action == top.EditRemove {
				out = append(out, r)
			}
		}
		return
	}
	m := typeKeys(screen(f, 120, 32), "8", "e")
	if m.aiForm == nil || m.aiForm.at != 1 {
		t.Fatal("the form is not on the first open field")
	}
	fail = errors.New("base_url: no")
	m = typeKeys(m, "b", tea.KeyTab, "z", tea.KeyRight, tea.KeyCtrlS)
	if m.aiForm == nil || !strings.Contains(m.draw().text(), "Not saved: base_url: no") {
		t.Fatalf("a refusal must stay in the form:\n%s", m.draw().text())
	}
	fail = nil
	m = typeKeys(m, tea.KeyCtrlS)
	w := writes()
	if r := w[len(w)-1]; m.aiForm != nil || r.Rev != "r1" || len(r.Values) != 2 || r.Values["base_url"] != "http://ab" || r.Values["routable"] != "no" {
		t.Errorf("saved %+v", r)
	}
	if !strings.Contains(m.draw().text(), "Saved studio. In use from now on.") {
		t.Error("no word about when it counts")
	}
	m = typeKeys(m, "a", "quick", tea.KeyTab, tea.KeyCtrlN, tea.KeyCtrlN, tea.KeyCtrlS)
	w = writes()
	if r := w[len(w)-1]; !r.New || r.Kind != top.AIAlias || r.Values["name"] != "quick" || r.Values["model"] != "studio/b" {
		t.Errorf("new alias %+v", r)
	}
	n := len(writes())
	m.lists[viewAI].id = "provider/studio"
	if m = typeKeys(m, "d"); m.aiAsk != nil {
		t.Error("the default provider must not be offered for removal")
	}
	m.lists[viewAI].id = "alias/haiku"
	if m = typeKeys(m, "d"); m.aiAsk != nil {
		t.Error("nor a built-in alias")
	}
	m.lists[viewAI].id = "provider/acme"
	if m = typeKeys(m, "d", "n"); m.aiAsk != nil || len(writes()) != n {
		t.Error("n must leave it")
	}
	m = typeKeys(m, "d", "y")
	w = writes()
	if r := w[len(w)-1]; r.Action != top.EditRemove || r.Name != "acme" || r.Rev != "r2" {
		t.Errorf("removed %+v", r)
	}
}

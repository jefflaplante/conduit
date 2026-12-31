package topui

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"conduit/internal/top"
)

// Typing, shared by the forms and the file editor, and that editor.

// key applies an editing key; false = it is not one. w is the width that
// the text flows in, 0 for a field of one line; page is how far PgUp goes.
func (i input) key(k tea.KeyMsg, w, page int) (input, bool) {
	s := k.String()
	switch s {
	case "enter":
		if w == 0 {
			return i, false
		}
		return i.insert([]rune{'\n'}), true
	case "left":
		i.c = max(i.c-1, 0)
	case "right":
		i.c = min(i.c+1, len(i.r))
	case "home", "ctrl+a":
		i.c = i.home()
	case "end", "ctrl+e":
		i.c = i.end()
	case "backspace":
		return i.remove(i.c-1, i.c), true
	case "delete", "ctrl+d":
		return i.remove(i.c, i.c+1), true // the cursor stays before what went
	case "ctrl+u":
		return i.remove(i.home(), i.c), true
	case "ctrl+k":
		return i.remove(i.c, i.end()), true
	case "up", "down", "pgup", "pgdown":
		if w == 0 {
			return i, false
		}
		d, n := 1, 1
		if s == "up" || s == "pgup" {
			d = -1
		}
		if strings.HasPrefix(s, "pg") {
			n = page
		}
		c, ok := vertical(i.r, i.c, w, d*n)
		if !ok && n == 1 {
			return i, false
		}
		i.c = c
	default:
		if (k.Type != tea.KeyRunes && k.Type != tea.KeySpace) || k.Alt {
			return i, false
		}
		t := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(string(k.Runes))
		if w == 0 {
			t = strings.ReplaceAll(t, "\n", " ")
		}
		return i.insert([]rune(t)), true
	}
	return i, true
}

// typed draws a field of one line; a long text moves under the cursor.
func (g *grid) typed(y, x, w int, in input, on bool, k ink) {
	if on {
		for c := x; c < x+w; c++ {
			g.put(y, c, " ", k.on(bgHead))
		}
	}
	from := 0
	for on && from < in.c && textWidth(string(in.r[from:in.c])) > w-1 {
		from++
	}
	text := string(in.r[from:])
	if !on {
		text = cut(text, w)
	}
	at := x
	for j, r := range []rune(text) {
		if at+cellWidth(r) > x+w {
			break
		}
		ink := k
		if on && from+j == in.c {
			ink = ink.on(bgSel)
		}
		at = g.put(y, at, show(r), ink)
	}
	if on && in.c == len(in.r) {
		g.put(y, at, " ", k.on(bgSel))
	}
}

// flowed draws a text of many lines from line first on, or round the cursor
// when first is -1. inkAt gives each stretch its colour.
func (g *grid) flowed(y, x, w, rows int, in input, on bool, first int, inkAt func(span) ink) {
	ls := flow(in.r, w)
	cur := 0
	if on {
		cur = lineOf(ls, in.c)
	}
	if first < 0 {
		first = max(cur-rows/2, 0)
	}
	first = min(first, max(len(ls)-rows, 0))
	for i := first; i < len(ls) && i < first+rows; i++ {
		at, k := x, inkAt(ls[i])
		for j := ls[i].a; j < ls[i].b; j++ {
			ink := k
			if on && j == in.c {
				ink = ink.on(bgSel)
			}
			at = g.put(y, at, show(in.r[j]), ink)
		}
		if on && i == cur && in.c == ls[i].b {
			g.put(y, at, " ", k.on(bgSel))
		}
		y++
	}
	if left := len(ls) - first - rows; left > 0 {
		g.right(y-1, x+w, " ↓ "+plural(left, "more line", "more lines")+" ", fg(cMuted).on(bgBar))
	}
}

// ---- The file editor ----

// fileEdit is an open core file: read first, changed after e.
type fileEdit struct {
	f       top.File
	in      input
	was     string
	top     int // the first line shown while reading
	editing bool
	loading bool
	saving  bool
	leaving bool // Esc was pressed with changes
	err     string
	undo    []input
	word    bool // the last change was a typed character of a word
	// skill is the skill whose text this is, nil for a core file.
	skill *top.Skill
	atEnd bool // the cursor starts behind the text
}

func (d *fileEdit) changed() bool { return string(d.in.r) != d.was }

// keepUndo remembers in, the text before a change. A word is one step.
func (d *fileEdit) keepUndo(in input, k tea.KeyMsg) {
	word := k.Type == tea.KeyRunes && len(k.Runes) == 1
	if !word || !d.word {
		size := len(in.r)
		from := len(d.undo)
		for from > 0 && size < 4<<20 { // 16 MiB of runes at most
			from--
			size += len(d.undo[from].r)
		}
		d.undo = append(append([]input{}, d.undo[from:]...), in)
	}
	d.word = word
}

func (m Model) fileSize() (w, rows int) { return max(m.w-2-6-1, 10), max(m.h-3-7, 1) }

func (m Model) fileKey(k tea.KeyMsg) (Model, tea.Cmd) {
	d := *m.file
	m.file = &d
	s := k.String()
	w, rows := m.fileSize()
	if d.loading || d.saving {
		if s == "esc" {
			m.file = nil
			if d.saving {
				m.say("The text was sent already.", true)
			}
		}
		return m, nil
	}
	if !d.editing {
		last := max(len(flow(d.in.r, w))-rows, 0)
		switch s {
		case "esc", "q", "enter":
			m.file = nil
		case "e":
			if m.o.NoStop != "" {
				m.say(m.o.NoStop, true)
				return m, nil
			}
			ls := flow(d.in.r, w)
			d.in.c = ls[min(d.top, len(ls)-1)].a
			d.editing = true
		case "up", "k":
			d.top--
		case "down", "j":
			d.top++
		case "pgup", "ctrl+b":
			d.top -= rows - 1
		case "pgdown", "ctrl+f", " ":
			d.top += rows - 1
		case "home", "g":
			d.top = 0
		case "end", "G":
			d.top = last
		}
		d.top = min(max(d.top, 0), last)
		return m, nil
	}
	leaving := d.leaving
	d.leaving = false
	switch s {
	case "esc":
		switch {
		case !d.changed():
		case !leaving:
			d.leaving = true
			return m, nil
		default:
			d.in = input{r: []rune(d.was)}
		}
		if d.f.Missing {
			m.file = nil
			return m, nil
		}
		d.editing, d.err, d.undo = false, "", nil
		d.top = max(lineOf(flow(d.in.r, w), d.in.c)-rows/2, 0)
		return m, nil
	case "ctrl+s":
		if !d.changed() && !d.f.Missing {
			d.editing = false
			m.say("Nothing was changed.", false)
			return m, nil
		}
		d.saving, d.err = true, ""
		if d.skill != nil {
			return m, m.askSkill(top.SkillRequest{Action: top.EditSave, ID: d.skill.ID, Text: string(d.in.r), Rev: d.f.Rev}, d.f.Name)
		}
		return m, m.askFile(top.FileRequest{Action: top.EditSave, Name: d.f.Name, Text: string(d.in.r), Rev: d.f.Rev})
	case "ctrl+z":
		if n := len(d.undo); n > 0 {
			d.in, d.undo, d.word = d.undo[n-1], d.undo[:n-1:n-1], false
		}
		return m, nil
	case "ctrl+home":
		d.in.c = 0
		return m, nil
	case "ctrl+end":
		d.in.c = len(d.in.r)
		return m, nil
	case "tab":
		k = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("  ")}
	}
	before := d.in
	next, _ := d.in.key(k, w, rows-1)
	if string(next.r) != string(before.r) {
		d.keepUndo(before, k)
	} else {
		d.word = false
	}
	d.in = next
	return m, nil
}

// fileDone takes the gateway's answer about the open file.
func (m Model) fileDone(a filesMsg) Model {
	if m.file == nil || m.file.f.Name != a.req.Name || (m.file.skill != nil) != a.skill {
		if a.req.Action == top.EditSave { // closed while it was saved
			if a.err != nil {
				m.say(a.req.Name+" was not saved: "+a.err.Error(), true)
			} else if len(a.files) == 1 && a.files[0].Conflict {
				m.say(a.req.Name+" was not saved: it had changed.", true)
			}
		}
		return m
	}
	d := *m.file
	m.file = &d
	if a.err == nil && len(a.files) != 1 {
		a.err = fmt.Errorf("the gateway's answer is not one this command knows")
	}
	if a.req.Action == top.EditGet {
		if a.err == nil && a.files[0].Problem != "" {
			a.err = fmt.Errorf("%s", a.files[0].Problem)
		}
		if a.err != nil {
			m.file = nil
			m.say(a.req.Name+": "+a.err.Error(), true)
			return m
		}
		d.loading, d.f = false, a.files[0]
		d.was, d.in = d.f.Text, input{r: []rune(d.f.Text)}
		if d.atEnd {
			d.in.c = len(d.in.r)
		}
		if d.f.Missing && !d.editing {
			m.file = nil
			m.say(d.f.Name+" does not exist. e writes it.", true)
		}
		return m
	}
	d.saving = false
	switch {
	case a.err != nil:
		d.err = "Not saved: " + a.err.Error()
	case a.files[0].Conflict:
		d.f.Rev, d.f.Missing = a.files[0].Rev, a.files[0].Missing
		d.err = "Not saved: the file has changed since you opened it. Ctrl+S again puts your text in its place and keeps the other as " + a.kept() + ".bak; Esc twice drops yours."
	default:
		d.f = a.files[0]
		d.was, d.editing, d.undo = string(d.in.r), false, nil
		w, rows := m.fileSize()
		d.top = max(lineOf(flow(d.in.r, w), d.in.c)-rows/2, 0)
		if a.note != "" {
			a.note = " " + a.note
		}
		m.say("Saved "+d.f.Name+". It counts from the next message on."+a.note, a.note != "")
	}
	return m
}

// mdInk colours headings.
func mdInk(r []rune) func(span) ink {
	return func(s span) ink {
		a := s.a
		for a > 0 && r[a-1] != '\n' { // a heading may go over two lines
			a--
		}
		if a < len(r) && r[a] == '#' {
			return bold(cLabel)
		}
		return fg(cText)
	}
}

func (m Model) fileBox(g *grid) {
	d := m.file
	g.dim()
	y, x, in := g.frame(g.w, g.h-3, d.f.Name, bold(cWhite), bgBox)
	if d.loading {
		g.put(y, x, "Asking the gateway…", fg(cMuted))
		return
	}
	w, rows := m.fileSize()
	what := size(uint64(len(string(d.in.r)))) + ", " + plural(len(flow(d.in.r, 1<<30)), "line", "lines")
	switch {
	case d.f.Missing:
		what = "new"
	case d.f.Changed != nil && !d.editing:
		what += ", changed " + ago(m.snap.Time, *d.f.Changed)
	}
	if d.editing {
		line := 1 + strings.Count(string(d.in.r[:d.in.c]), "\n")
		what += fmt.Sprintf(", at line %d", line)
		if d.changed() {
			what += ", not saved"
		}
	}
	g.put(y-2, x+textWidth(d.f.Name)+2, " "+what+" ", fg(cMuted))

	bottom := g.h - 4
	foot, k := "Read in "+d.f.Use+".", fg(cMuted)
	if d.skill != nil {
		foot, k = skillFoot(m.skillNow(*d.skill))
	}
	switch {
	case d.saving:
		foot = "Saving…"
	case d.leaving:
		foot, k = "Esc again throws the changes away; Ctrl+S saves them.", bold(cWarn)
	case d.err != "":
		foot, k = d.err, bold(cCrit)
	}
	for i, l := range wrap(foot, in, 2) {
		g.put(bottom-1+i, x, l, k)
	}
	first := d.top
	if d.editing {
		first = -1
	}
	if len(d.in.r) == 0 && !d.editing {
		g.put(y, x, "Empty.", fg(cMuted))
		return
	}
	g.flowed(y, x, w, rows, d.in, d.editing, first, mdInk(d.in.r))
}

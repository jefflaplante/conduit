package configui

import (
	tea "github.com/charmbracelet/bubbletea"
)

func (m Model) key(msg tea.KeyMsg) (Model, tea.Cmd) {
	k := msg.String()
	if k == "ctrl+c" {
		m.done = true
		return m, nil
	}
	if m.loading || m.snap == nil {
		if k == "esc" || k == "q" {
			m.done = true
		}
		return m, nil
	}
	if m.busy {
		return m, nil
	}
	switch m.mode {
	case modeText:
		return m.keyText(msg)
	case modeChoice:
		return m.keyChoice(k)
	case modeArea:
		return m.keyArea(msg)
	case modeFilter:
		return m.keyFilter(msg)
	case modeReview:
		return m.keyReview(k)
	case modeQuit:
		switch k {
		case "y", "d":
			m.done = true
		case "s":
			return m.startReview()
		case "n", "esc":
			m.mode = modeBrowse
		}
		return m, nil
	}
	return m.keyBrowse(k)
}

func (m Model) startReview() (Model, tea.Cmd) {
	if len(m.pending) == 0 {
		m.mode = modeBrowse
		m.say("Nothing to save.")
		return m, nil
	}
	m.busy = true
	m.status = ""
	return m, m.planCmd()
}

func (m Model) keyBrowse(k string) (Model, tea.Cmd) {
	m.status = ""
	switch k {
	case "ctrl+s", "s":
		return m.startReview()
	case "/":
		m.mode = modeFilter
		m.filterBox.SetValue(m.filter)
		m.filterBox.CursorEnd()
		return m, m.filterBox.Focus()
	case "q":
		return m.leave(), nil
	case "]":
		m.moveSection(1)
		return m, nil
	case "[":
		m.moveSection(-1)
		return m, nil
	}
	if m.pane == paneSections {
		switch k {
		case "up", "k":
			m.moveSection(-1)
		case "down", "j":
			m.moveSection(1)
		case "home", "g":
			m.moveSection(-len(m.sections))
		case "end", "G":
			m.moveSection(len(m.sections))
		case "pgup":
			m.moveSection(-10)
		case "pgdown":
			m.moveSection(10)
		case "enter", "right", "l", "tab":
			if len(m.fields()) > 0 {
				m.pane = paneFields
				m.ensureVisible()
			}
		case "esc":
			if m.filter != "" {
				m.clearFilter()
				return m, nil
			}
			return m.leave(), nil
		}
		return m, nil
	}

	rows, _, _ := m.layout()
	r, c := position(rows, m.cur)
	switch k {
	case "esc":
		m.pane = paneSections
		if m.filter != "" {
			m.clearFilter()
		}
	case "left", "h":
		if c == 0 {
			m.pane = paneSections
		} else {
			m.cur--
		}
	case "right", "l":
		if r >= 0 && c < len(rows[r].fields)-1 {
			m.cur++
		}
	case "up", "k":
		m.moveRow(rows, r, c, -1)
	case "down", "j":
		m.moveRow(rows, r, c, 1)
	case "pgup":
		m.moveRow(rows, r, c, -6)
	case "pgdown":
		m.moveRow(rows, r, c, 6)
	case "home", "g":
		m.cur = 0
	case "end", "G":
		m.cur = max(0, len(m.fields())-1)
	case "tab":
		if m.cur < len(m.fields())-1 {
			m.cur++
		}
	case "shift+tab":
		if m.cur > 0 {
			m.cur--
		}
	case "enter", " ":
		return m.startEdit(k == " ")
	case "x", "delete", "backspace":
		m.reset()
	case "u":
		if f := m.current(); f != nil {
			if _, ok := m.pending[f.Key()]; ok {
				delete(m.pending, f.Key())
				m.say("Change to %s dropped.", f.Key())
			}
		}
	}
	m.ensureVisible()
	return m, nil
}

func (m Model) leave() Model {
	if len(m.pending) > 0 {
		m.mode = modeQuit
		return m
	}
	m.done = true
	return m
}

func (m *Model) clearFilter() {
	m.filter = ""
	m.filterBox.SetValue("")
	m.cur, m.scroll = 0, 0
	m.pane = paneSections
}

func (m *Model) moveSection(d int) {
	if m.filter != "" {
		m.clearFilter()
	}
	n := m.sec + d
	if n < 0 {
		n = 0
	}
	if n >= len(m.sections) {
		n = len(m.sections) - 1
	}
	if n != m.sec {
		m.sec, m.cur, m.scroll = n, 0, 0
	}
}

// position finds the row and column of field index cur.
func position(rows []gridRow, cur int) (int, int) {
	for r, row := range rows {
		for c, idx := range row.fields {
			if idx == cur {
				return r, c
			}
		}
	}
	return -1, 0
}

func (m *Model) moveRow(rows []gridRow, r, c, d int) {
	if r < 0 {
		return
	}
	n := r + d
	if n < 0 {
		n = 0
	}
	if n >= len(rows) {
		n = len(rows) - 1
	}
	if c >= len(rows[n].fields) {
		c = len(rows[n].fields) - 1
	}
	m.cur = rows[n].fields[c]
}

// reset removes the key, putting the field back to its default.
func (m *Model) reset() {
	f := m.current()
	if f == nil {
		return
	}
	if why := m.locked(f); why != "" {
		m.fail("%s", why)
		return
	}
	if !m.rawHas(f) {
		if _, ok := m.pending[f.Key()]; ok {
			delete(m.pending, f.Key())
			return
		}
		m.say("%s is not set in the file; it already uses its default.", f.Key())
		return
	}
	m.setPending(f, nil, true)
	m.say("%s will be removed from the file and use its default.", f.Key())
}

const defaultChoice = "(default)"

func (m Model) startEdit(space bool) (Model, tea.Cmd) {
	f := m.current()
	if f == nil {
		return m, nil
	}
	if why := m.locked(f); why != "" {
		m.fail("%s", why)
		return m, nil
	}
	v, _ := m.value(f)
	m.editErr = ""
	_, _, cellW := m.layout()
	switch f.Kind {
	case KindBool:
		b, _ := v.(bool)
		m.setPending(f, !b, false)
		return m, nil
	case KindEnum:
		m.choices = append([]string{}, f.Options...)
		cur := scalarText(v)
		found := false
		for i, o := range m.choices {
			if o == cur {
				m.choice, found = i, true
			}
		}
		if !found && cur != "" {
			m.choices = append(m.choices, cur)
			m.choice = len(m.choices) - 1
		}
		m.choices = append(m.choices, defaultChoice)
		if cur == "" {
			m.choice = len(m.choices) - 1
		}
		m.mode = modeChoice
		m.ensureVisible()
		return m, nil
	case KindList, KindJSON:
		if space {
			return m, nil
		}
		_, midW, _, bodyH := m.dims()
		m.area.SetWidth(midW - 4)
		h := bodyH - 8
		if h > 14 {
			h = 14
		}
		if h < 3 {
			h = 3
		}
		m.area.SetHeight(h)
		m.area.SetValue(editText(f, v))
		for m.area.Line() > 0 {
			m.area.CursorUp()
		}
		m.area.CursorStart()
		m.mode = modeArea
		cmd := m.area.Focus()
		m.ensureVisible()
		return m, cmd
	}
	if space {
		return m, nil
	}
	text := editText(f, v)
	if s, _ := v.(string); f.Kind == KindSecret && s != "" && s[0] != '$' {
		text = "" // a redacted literal: nothing to edit, only to replace
	}
	m.input.SetValue(text)
	m.input.CursorEnd()
	m.input.Width = cellW - 3
	m.mode = modeText
	return m, m.input.Focus()
}

func (m *Model) commit(text string) bool {
	f := m.current()
	if f == nil {
		return true
	}
	v, del, err := parseInput(f, text)
	if err != nil {
		m.editErr = err.Error()
		return false
	}
	m.setPending(f, v, del)
	m.editErr = ""
	return true
}

func (m Model) keyText(msg tea.KeyMsg) (Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.mode, m.editErr = modeBrowse, ""
		m.input.Blur()
	case "enter":
		if m.commit(m.input.Value()) {
			m.mode = modeBrowse
			m.input.Blur()
		}
	default:
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		return m, cmd
	}
	m.ensureVisible()
	return m, nil
}

func (m Model) keyArea(msg tea.KeyMsg) (Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.mode, m.editErr = modeBrowse, ""
		m.area.Blur()
	case "ctrl+s", "alt+enter", "ctrl+d":
		if m.commit(m.area.Value()) {
			m.mode = modeBrowse
			m.area.Blur()
		}
	default:
		var cmd tea.Cmd
		m.area, cmd = m.area.Update(msg)
		return m, cmd
	}
	m.ensureVisible()
	return m, nil
}

func (m Model) keyChoice(k string) (Model, tea.Cmd) {
	switch k {
	case "esc":
		m.mode = modeBrowse
	case "up", "k":
		if m.choice > 0 {
			m.choice--
		}
	case "down", "j":
		if m.choice < len(m.choices)-1 {
			m.choice++
		}
	case "home":
		m.choice = 0
	case "end":
		m.choice = len(m.choices) - 1
	case "enter", " ":
		if f := m.current(); f != nil {
			if c := m.choices[m.choice]; c == defaultChoice {
				m.setPending(f, nil, true)
			} else {
				m.setPending(f, c, false)
			}
		}
		m.mode = modeBrowse
	}
	m.ensureVisible()
	return m, nil
}

func (m Model) keyFilter(msg tea.KeyMsg) (Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.mode = modeBrowse
		m.filterBox.Blur()
		m.clearFilter()
		return m, nil
	case "enter", "down", "tab":
		m.mode = modeBrowse
		m.filterBox.Blur()
		if len(m.fields()) > 0 {
			m.pane = paneFields
		}
		m.ensureVisible()
		return m, nil
	}
	var cmd tea.Cmd
	m.filterBox, cmd = m.filterBox.Update(msg)
	if v := m.filterBox.Value(); v != m.filter {
		m.filter, m.cur, m.scroll = v, 0, 0
	}
	return m, cmd
}

func (m Model) keyReview(k string) (Model, tea.Cmd) {
	switch k {
	case "esc", "q", "n":
		m.mode, m.review, m.reviewErr = modeBrowse, nil, nil
	case "up", "k":
		if m.reviewScroll > 0 {
			m.reviewScroll--
		}
	case "down", "j":
		m.reviewScroll++
	case "enter", "y":
		if m.reviewErr == nil && m.review != nil && len(m.review.Changes) > 0 {
			m.busy = true
			return m, m.applyCmd()
		}
		if m.reviewErr == nil {
			// Every edit already matched the file.
			m.pending = map[string]*edit{}
			m.mode, m.review = modeBrowse, nil
		}
	}
	return m, nil
}

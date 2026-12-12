package configui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

const (
	leftWidth   = 22
	helpWidth   = 34
	minCell     = 30
	maxCols     = 3
	colGap      = 2
	helpMinTerm = 104
)

// dims returns the inner widths of the three panes and their inner height.
// helpW is 0 when the terminal is too narrow for the help pane.
func (m Model) dims() (leftW, midW, helpW, bodyH int) {
	leftW = leftWidth
	if m.width >= helpMinTerm {
		helpW = helpWidth
	}
	midW = m.width - (leftW + 2) - 2
	if helpW > 0 {
		midW -= helpW + 2
	}
	if midW < 20 {
		midW = 20
	}
	// header, optional notice, status, hints; panes have a border.
	bodyH = m.height - 3 - 2
	if m.snap != nil && m.snap.Notice != "" {
		bodyH--
	}
	if bodyH < 4 {
		bodyH = 4
	}
	return
}

// gridRow is one row of the fields grid.
type gridRow struct {
	header string // set on the first row of a group
	fields []int  // indexes into fields()
	wide   bool
}

// layout places the visible fields in rows: narrow fields side by side,
// wide ones (lists, JSON) on a row of their own.
func (m Model) layout() (rows []gridRow, cols, cellW int) {
	_, midW, _, _ := m.dims()
	inner := midW - 2 // one space of padding each side
	cols = inner / minCell
	if cols < 1 {
		cols = 1
	}
	if cols > maxCols {
		cols = maxCols
	}
	cellW = (inner - (cols-1)*colGap) / cols
	idx := 0
	for _, g := range m.groups() {
		first := true
		var row []int
		flush := func() {
			if len(row) == 0 {
				return
			}
			r := gridRow{fields: row}
			if first {
				r.header, first = g.Title, false
			}
			rows = append(rows, r)
			row = nil
		}
		for _, f := range g.Fields {
			if f.Wide {
				flush()
				r := gridRow{fields: []int{idx}, wide: true}
				if first {
					r.header, first = g.Title, false
				}
				rows = append(rows, r)
			} else {
				row = append(row, idx)
				if len(row) == cols {
					flush()
				}
			}
			idx++
		}
		flush()
	}
	return rows, cols, cellW
}

// rowLines renders one grid row: its group header, its cells, and a
// blank line. first is true for the first row of the pane.
func (m Model) rowLines(row gridRow, first bool, fs []*Field, cellW, inner int) []string {
	var lines []string
	if row.header != "" {
		if !first {
			lines = append(lines, "")
		}
		title := m.st.groupTitle.Render(row.header)
		rule := inner - lipgloss.Width(title) - 1
		if rule < 0 {
			rule = 0
		}
		lines = append(lines, title+" "+m.st.rule.Render(strings.Repeat("─", rule)))
	}
	w := cellW
	if row.wide {
		w = inner
	}
	cells := make([]string, 0, len(row.fields)*2)
	for i, idx := range row.fields {
		if i > 0 {
			cells = append(cells, strings.Repeat(" ", colGap))
		}
		cells = append(cells, m.cell(fs[idx], idx == m.cur && m.pane == paneFields, w))
	}
	lines = append(lines, strings.Split(lipgloss.JoinHorizontal(lipgloss.Top, cells...), "\n")...)
	return append(lines, "")
}

// rowHeight is len(rowLines) without rendering, except for the row being
// edited, whose open editor decides its height.
func (m Model) rowHeight(row gridRow, first bool, fs []*Field, cellW, inner int) int {
	if m.mode != modeBrowse && m.pane == paneFields {
		for _, idx := range row.fields {
			if idx == m.cur {
				return len(m.rowLines(row, first, fs, cellW, inner))
			}
		}
	}
	h := 3 // label, control, blank
	if row.header != "" {
		h++
		if !first {
			h++
		}
	}
	return h
}

// body renders lines [from, from+h) of the fields grid and reports the
// grid's total height and the lines the focused row occupies (its group
// header included). Only rows in view are rendered. h <= 0 renders none.
func (m Model) body(from, h int) (lines []string, total, curTop, curBottom int) {
	rows, _, cellW := m.layout()
	_, midW, _, _ := m.dims()
	inner := midW - 2
	fs := m.fields()
	lines = make([]string, 0, max(h, 0))
	for i, row := range rows {
		rh := m.rowHeight(row, i == 0, fs, cellW, inner)
		top := total
		total += rh
		for _, idx := range row.fields {
			if idx == m.cur {
				curTop, curBottom = top, total-2
			}
		}
		if h <= 0 || total <= from || top >= from+h {
			continue
		}
		for j, l := range m.rowLines(row, i == 0, fs, cellW, inner) {
			if n := top + j; n >= from && n < from+h {
				lines = append(lines, l)
			}
		}
	}
	return lines, total, curTop, curBottom
}

// ensureVisible scrolls the fields pane so the focused row shows.
func (m *Model) ensureVisible() {
	if m.snap == nil {
		return
	}
	_, total, top, bottom := m.body(0, 0)
	_, _, _, bodyH := m.dims()
	h := bodyH - m.filterLines()
	if bottom >= m.scroll+h {
		m.scroll = bottom - h + 1
	}
	if top < m.scroll {
		m.scroll = top
	}
	if maxScroll := total - h; m.scroll > maxScroll {
		m.scroll = max(0, maxScroll)
	}
	if m.scroll < 0 {
		m.scroll = 0
	}
}

func (m Model) filterLines() int {
	if m.mode == modeFilter || m.filter != "" {
		return 2
	}
	return 0
}

// cell renders one field: a label line and a control line, plus the open
// editor (input, dropdown or text area) when it is being edited.
func (m Model) cell(f *Field, focused bool, w int) string {
	v, src := m.value(f)
	lock := m.locked(f)

	mark := "  "
	switch {
	case src == srcPending:
		mark = m.st.pending.Render("● ")
	case lock != "":
		mark = m.st.locked.Render("⊘ ")
	}
	labelStyle := m.st.label
	if focused {
		labelStyle = m.st.labelFocus
	}
	label := mark + labelStyle.Render(clip(f.Label, w-2))

	editing := focused && m.mode != modeBrowse
	var control string
	var extra []string
	switch {
	case editing && m.mode == modeText:
		control = m.st.controlFocus.Width(w).Render(" " + m.input.View())
	case editing && m.mode == modeArea:
		control = m.st.menu.Width(w - 2).Render(m.area.View())
		hint := "ctrl+s keep · esc cancel"
		if f.Kind == KindList {
			hint = "one per line · " + hint
		}
		extra = append(extra, m.st.hint.Render(clip(hint, w)))
	default:
		control = m.control(f, v, src, focused, w)
		if editing && m.mode == modeChoice {
			extra = append(extra, m.menu(w))
		}
	}
	out := []string{label, control}
	out = append(out, extra...)
	if editing && m.editErr != "" {
		out = append(out, m.st.err.Width(w).Render(m.editErr))
	}
	return lipgloss.NewStyle().Width(w).Render(strings.Join(out, "\n"))
}

// control is the closed, one-line look of a field's value.
func (m Model) control(f *Field, v interface{}, src string, focused bool, w int) string {
	style := m.st.control
	if v == nil || src == srcDefault {
		style = m.st.unset
	}
	if focused {
		style = m.st.controlFocus
	}
	text, suffix := "", ""
	switch f.Kind {
	case KindBool:
		if b, _ := v.(bool); b {
			text = "◉ on"
		} else {
			text = "○ off"
		}
	case KindEnum:
		text, suffix = scalarText(v), "▾"
	case KindList, KindJSON:
		suffix = "✎"
		if v != nil {
			text = displayText(f, v)
		}
	default:
		if v != nil {
			text = displayText(f, v)
		}
	}
	if text == "" {
		text = "—"
	}
	if src == srcDefault {
		text += "  (default)"
	}
	room := w - 2
	if suffix != "" {
		room -= 2
	}
	text = clip(text, room)
	pad := room - lipgloss.Width(text)
	if pad < 0 {
		pad = 0
	}
	line := " " + text + strings.Repeat(" ", pad)
	if suffix != "" {
		line += " " + suffix
	}
	return style.Render(line + " ")
}

// menu renders the open dropdown.
func (m Model) menu(w int) string {
	const maxShown = 8
	start := 0
	if len(m.choices) > maxShown {
		start = m.choice - maxShown/2
		if start < 0 {
			start = 0
		}
		if start > len(m.choices)-maxShown {
			start = len(m.choices) - maxShown
		}
	}
	end := start + maxShown
	if end > len(m.choices) {
		end = len(m.choices)
	}
	inner := w - 2
	var rows []string
	for i := start; i < end; i++ {
		text := clip(m.choices[i], inner-2)
		line := " " + text + strings.Repeat(" ", max(0, inner-1-lipgloss.Width(text)))
		if i == m.choice {
			rows = append(rows, m.st.menuActive.Render(line))
		} else {
			rows = append(rows, m.st.menuItem.Render(line))
		}
	}
	return m.st.menu.Render(strings.Join(rows, "\n"))
}

// clip shortens s to at most w cells, on one line.
func clip(s string, w int) string {
	s = strings.Join(strings.Fields(s), " ")
	if w <= 0 {
		return ""
	}
	if lipgloss.Width(s) <= w {
		return s
	}
	r := []rune(s)
	for len(r) > 0 && lipgloss.Width(string(r))+1 > w {
		r = r[:len(r)-1]
	}
	return string(r) + "…"
}

// window returns h lines of lines starting at from, padded.
func window(lines []string, from, h int) []string {
	out := make([]string, 0, h)
	for i := from; i < from+h; i++ {
		if i >= 0 && i < len(lines) {
			out = append(out, lines[i])
		} else {
			out = append(out, "")
		}
	}
	return out
}

func (m Model) paneBox(focused bool, w, h int, lines []string) string {
	style := m.st.pane
	if focused {
		style = m.st.paneFocus
	}
	fit := lipgloss.NewStyle().MaxWidth(w)
	for i := range lines {
		lines[i] = fit.Render(lines[i])
	}
	return style.Width(w).Height(h).MaxHeight(h + 2).Render(strings.Join(lines, "\n"))
}

func (m Model) sectionsPane(w, h int) string {
	counts := map[string]int{}
	for _, e := range m.pending {
		key := generalKey
		for _, s := range m.sections {
			if s.Key == e.field.Path[0] {
				key = s.Key
			}
		}
		counts[key]++
	}
	lines := make([]string, 0, len(m.sections))
	for i, s := range m.sections {
		badge := ""
		if n := counts[s.Key]; n > 0 {
			badge = fmt.Sprintf(" ●%d", n)
		}
		name := clip(s.Title, w-3-len([]rune(badge)))
		pad := strings.Repeat(" ", max(0, w-2-lipgloss.Width(name)-len([]rune(badge))))
		switch {
		case i == m.sec && m.filter == "" && m.pane == paneSections:
			lines = append(lines, m.st.secFocus.Render(" "+name+pad+badge+" "))
		case i == m.sec && m.filter == "":
			lines = append(lines, m.st.secActive.Render("▸"+name)+pad+m.st.pending.Render(badge))
		default:
			lines = append(lines, m.st.secItem.Render(" "+name)+pad+m.st.pending.Render(badge))
		}
	}
	from := 0
	if m.sec >= h {
		from = m.sec - h + 1
	}
	return m.paneBox(m.pane == paneSections && m.mode == modeBrowse, w, h, window(lines, from, h))
}

func (m Model) fieldsPane(w, h int) string {
	var top []string
	if m.filterLines() > 0 {
		box := m.filterBox.View()
		if m.mode != modeFilter {
			box = m.st.muted.Render("/ ") + m.filter
		}
		n := len(m.fields())
		top = []string{" " + box + m.st.muted.Render(fmt.Sprintf("   %d %s", n, matches(n))), ""}
	}
	vh := h - len(top)
	view, total, _, _ := m.body(m.scroll, vh)
	if total == 0 {
		view = []string{"", m.st.muted.Render(" Nothing here.")}
	}
	view = window(view, 0, vh)
	for i := range view {
		view[i] = " " + view[i]
	}
	// A mark on the last line when more follows.
	if m.scroll+vh < total-1 {
		view[len(view)-1] = m.st.muted.Render(strings.Repeat(" ", max(0, w-8)) + "more ↓")
	}
	return m.paneBox(m.pane == paneFields || m.mode == modeFilter, w, h, append(top, view...))
}

func matches(n int) string {
	if n == 1 {
		return "match"
	}
	return "matches"
}

func (m Model) helpPane(w, h int) string {
	f := m.current()
	if f == nil || (m.pane == paneSections && m.filter == "") {
		var lines []string
		if m.sec < len(m.sections) {
			s := m.sections[m.sec]
			lines = append(lines, m.st.bold.Render(s.Title), "")
			n := s.FieldCount()
			lines = append(lines, wrap(m.st.muted, fmt.Sprintf("%d %s in %d %s.", n, plural(n, "setting"), len(s.Groups), plural(len(s.Groups), "block")), w)...)
			lines = append(lines, "")
			lines = append(lines, wrap(m.st.muted, "Press enter to edit this section, or / to search every setting by name.", w)...)
		}
		return m.paneBox(false, w, h, window(lines, 0, h))
	}
	v, src := m.value(f)
	var lines []string
	lines = append(lines, wrap(m.st.bold, f.Label, w)...)
	lines = append(lines, wrap(m.st.accent, f.Key(), w)...)
	lines = append(lines, "")
	kind := f.Kind.String()
	if f.Kind == KindEnum {
		kind += ": " + strings.Join(f.Options, ", ")
	}
	lines = append(lines, wrap(m.st.muted, "Type   "+kind, w)...)
	now := "—"
	if v != nil {
		now = displayText(f, v)
	}
	lines = append(lines, wrap(m.st.muted, "Now    "+clip(now, 3*w)+" ("+src+")", w)...)
	if m.snap.Live != nil && m.snap.Live(f.Path) {
		lines = append(lines, m.st.live.Render("Applies at once, no restart"))
	} else {
		lines = append(lines, m.st.restart.Render("Applies after a gateway restart"))
	}
	if why := m.locked(f); why != "" {
		lines = append(lines, "")
		lines = append(lines, wrap(m.st.warn, "Locked: "+why, w)...)
	} else if r := risk(f); r != "" {
		lines = append(lines, "")
		lines = append(lines, wrap(m.st.warn, "Sensitive: "+r, w)...)
	}
	if f.Doc != "" {
		lines = append(lines, "")
		lines = append(lines, wrap(lipgloss.NewStyle(), f.Doc, w)...)
	}
	return m.paneBox(false, w, h, window(lines, 0, h))
}

func wrap(style lipgloss.Style, text string, w int) []string {
	return strings.Split(style.Width(w).Render(text), "\n")
}

func (m Model) header() string {
	title := m.st.title.Render("Conduit config")
	where := ""
	if m.snap != nil {
		where = m.snap.Path
		if m.snap.Source != "" {
			where += " · " + m.snap.Source
		}
	}
	right := ""
	if n := len(m.pending); n > 0 {
		right = m.st.pending.Render(fmt.Sprintf("● %d unsaved %s ", n, plural(n, "change")))
	}
	room := m.width - lipgloss.Width(title) - lipgloss.Width(right)
	where = clip(where, room-3)
	pad := strings.Repeat(" ", max(0, room-2-lipgloss.Width(where)))
	return title + "  " + m.st.muted.Render(where) + pad + right
}

func (m Model) hints() string {
	type kv struct{ k, v string }
	var hs []kv
	switch m.mode {
	case modeText:
		hs = []kv{{"enter", "keep"}, {"esc", "cancel"}, {"empty", "back to default"}}
	case modeChoice:
		hs = []kv{{"↑↓", "choose"}, {"enter", "keep"}, {"esc", "cancel"}}
	case modeArea:
		hs = []kv{{"ctrl+s", "keep"}, {"esc", "cancel"}}
	case modeFilter:
		hs = []kv{{"enter", "go to matches"}, {"esc", "clear"}}
	case modeQuit:
		hs = []kv{{"s", "review and save"}, {"y", "discard and leave"}, {"n", "keep editing"}}
	default:
		if m.pane == paneSections {
			hs = []kv{{"↑↓", "section"}, {"enter", "open"}, {"/", "search"}, {"s", "review and save"}, {"esc", "leave"}}
		} else {
			hs = []kv{{"←↑↓→", "move"}, {"enter", "edit"}, {"x", "default"}, {"u", "undo"}, {"/", "search"}, {"s", "review and save"}, {"esc", "sections"}}
		}
	}
	parts := make([]string, 0, len(hs))
	for _, h := range hs {
		parts = append(parts, m.st.hintKey.Render(h.k)+" "+m.st.hint.Render(h.v))
	}
	return lipgloss.NewStyle().MaxWidth(m.width).Render(" " + strings.Join(parts, m.st.hint.Render("  ·  ")))
}

func (m Model) statusLine() string {
	switch {
	case m.mode == modeQuit:
		n := len(m.pending)
		return m.st.warn.Render(fmt.Sprintf(" %d unsaved %s. Leave without saving?", n, plural(n, "change")))
	case m.busy:
		return m.st.muted.Render(" Working…")
	case m.status == "":
		if f := m.current(); f != nil && m.pane == paneFields {
			_, _, helpW, _ := m.dims()
			if helpW == 0 {
				return m.st.muted.Render(clip(" "+f.Key()+"  "+f.Doc, m.width))
			}
		}
		return ""
	case m.statusErr:
		return m.st.err.Render(clip(" "+m.status, m.width))
	}
	return m.st.good.Render(clip(" "+m.status, m.width))
}

// View renders the editor at the size of its last WindowSizeMsg.
func (m Model) View() string {
	if m.loadErr != nil {
		return m.header() + "\n\n" + m.st.err.Width(m.width).Render(" Could not load the config: "+m.loadErr.Error()) +
			"\n\n" + m.st.hint.Render(" esc leave")
	}
	if m.snap == nil {
		return m.header() + "\n\n" + m.st.muted.Render(" Loading…")
	}
	parts := []string{m.header()}
	if m.snap.Notice != "" {
		parts = append(parts, m.st.warn.Render(clip(" "+m.snap.Notice, m.width)))
	}
	leftW, midW, helpW, bodyH := m.dims()
	if m.mode == modeReview {
		parts = append(parts, m.reviewPane(m.width-2, bodyH))
	} else {
		panes := []string{m.sectionsPane(leftW, bodyH), m.fieldsPane(midW, bodyH)}
		if helpW > 0 {
			panes = append(panes, m.helpPane(helpW, bodyH))
		}
		parts = append(parts, lipgloss.JoinHorizontal(lipgloss.Top, panes...))
	}
	if m.mode == modeReview {
		parts = append(parts, m.statusLine(), m.reviewHints())
	} else {
		parts = append(parts, m.statusLine(), m.hints())
	}
	return strings.Join(parts, "\n")
}

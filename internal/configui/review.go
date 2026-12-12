package configui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// reviewPane lists what a save would change, before anything is written.
func (m Model) reviewPane(w, h int) string {
	var lines []string
	add := func(s ...string) { lines = append(lines, s...) }
	switch {
	case m.reviewErr != nil:
		add(m.st.bold.Render(" The change was not accepted"), "")
		add(wrap(m.st.err, m.reviewErr.Error(), w-2)...)
		add("", m.st.muted.Render(" Nothing was saved. Go back and correct it."))
	case m.review == nil || len(m.review.Changes) == 0:
		add(m.st.bold.Render(" Nothing to save"), "")
		add(m.st.muted.Render(" Every edited value already matches the file."))
	default:
		n := len(m.review.Changes)
		add(m.st.bold.Render(fmt.Sprintf(" Review %d %s", n, plural(n, "change"))), "")
		for _, warn := range m.review.Warnings {
			add(wrap(m.st.warn, "⚠ "+warn, w-2)...)
		}
		if len(m.review.Warnings) > 0 {
			add("")
		}
		keyW := 0
		for _, c := range m.review.Changes {
			if l := lipgloss.Width(c.Path); l > keyW {
				keyW = l
			}
		}
		if keyW > w/3 {
			keyW = w / 3
		}
		valW := (w - keyW - 24) / 2
		if valW < 8 {
			valW = 8
		}
		if valW > 36 {
			valW = 36
		}
		for _, c := range m.review.Changes {
			when := m.st.restart.Render("after restart")
			switch {
			case c.Mode == ModeLive && c.InDatabase:
				when = m.st.live.Render("live, in db  ")
			case c.Mode == ModeLive:
				when = m.st.live.Render("live         ")
			case c.InDatabase:
				when = m.st.restart.Render("restart, db  ")
			}
			key := clip(c.Path, keyW)
			old := clip(c.Old, valW)
			line := " " + m.st.accent.Render(key) + strings.Repeat(" ", keyW-lipgloss.Width(key)+2) +
				m.st.muted.Render(old) + strings.Repeat(" ", valW-lipgloss.Width(old)) +
				m.st.muted.Render(" → ") + clip(c.New, valW)
			pad := w - 15 - lipgloss.Width(line)
			if pad < 1 {
				pad = 1
			}
			add(line + strings.Repeat(" ", pad) + when)
			if c.Risk != "" {
				add(m.st.warn.Render(clip("   sensitive: "+c.Risk, w-2)))
			}
		}
		if len(m.review.Unchanged) > 0 {
			add("", m.st.muted.Render(clip(" Already set: "+strings.Join(m.review.Unchanged, ", "), w-2)))
		}
	}
	if m.reviewScroll > len(lines)-1 {
		m.reviewScroll = max(0, len(lines)-1)
	}
	return m.paneBox(true, w, h, window(lines, m.reviewScroll, h))
}

func (m Model) reviewHints() string {
	if m.reviewErr != nil || m.review == nil || len(m.review.Changes) == 0 {
		return " " + m.st.hintKey.Render("esc") + " " + m.st.hint.Render("back")
	}
	return " " + m.st.hintKey.Render("enter") + " " + m.st.hint.Render("save") + m.st.hint.Render("  ·  ") +
		m.st.hintKey.Render("↑↓") + " " + m.st.hint.Render("scroll") + m.st.hint.Render("  ·  ") +
		m.st.hintKey.Render("esc") + " " + m.st.hint.Render("keep editing")
}

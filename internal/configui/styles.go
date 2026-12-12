package configui

import "github.com/charmbracelet/lipgloss"

type styles struct {
	title, muted, accent, bold       lipgloss.Style
	pane, paneFocus                  lipgloss.Style
	secItem, secActive, secFocus     lipgloss.Style
	groupTitle, rule                 lipgloss.Style
	label, labelFocus                lipgloss.Style
	control, controlFocus, unset     lipgloss.Style
	pending, locked, warn, err, good lipgloss.Style
	menu, menuItem, menuActive       lipgloss.Style
	live, restart                    lipgloss.Style
	hint, hintKey                    lipgloss.Style
}

// The palette follows the chat TUI (internal/tui/styles.go): 62 as the
// accent, 245 muted.
func newStyles(r *lipgloss.Renderer) styles {
	c := func(s string) lipgloss.Color { return lipgloss.Color(s) }
	border := lipgloss.RoundedBorder()
	return styles{
		title:        r.NewStyle().Bold(true).Foreground(c("15")).Background(c("62")).Padding(0, 1),
		muted:        r.NewStyle().Foreground(c("245")),
		accent:       r.NewStyle().Foreground(c("111")),
		bold:         r.NewStyle().Bold(true),
		pane:         r.NewStyle().Border(border).BorderForeground(c("240")),
		paneFocus:    r.NewStyle().Border(border).BorderForeground(c("62")),
		secItem:      r.NewStyle().Foreground(c("250")),
		secActive:    r.NewStyle().Bold(true).Foreground(c("111")),
		secFocus:     r.NewStyle().Bold(true).Foreground(c("15")).Background(c("62")),
		groupTitle:   r.NewStyle().Bold(true).Foreground(c("111")),
		rule:         r.NewStyle().Foreground(c("238")),
		label:        r.NewStyle().Foreground(c("245")),
		labelFocus:   r.NewStyle().Bold(true).Foreground(c("15")),
		control:      r.NewStyle().Foreground(c("252")).Background(c("236")),
		controlFocus: r.NewStyle().Foreground(c("15")).Background(c("62")),
		unset:        r.NewStyle().Foreground(c("243")).Background(c("236")).Italic(true),
		pending:      r.NewStyle().Foreground(c("220")),
		locked:       r.NewStyle().Foreground(c("243")),
		warn:         r.NewStyle().Foreground(c("214")),
		err:          r.NewStyle().Foreground(c("203")),
		good:         r.NewStyle().Foreground(c("78")),
		menu:         r.NewStyle().Border(border).BorderForeground(c("62")),
		menuItem:     r.NewStyle().Foreground(c("252")),
		menuActive:   r.NewStyle().Bold(true).Foreground(c("15")).Background(c("62")),
		live:         r.NewStyle().Foreground(c("78")),
		restart:      r.NewStyle().Foreground(c("214")),
		hint:         r.NewStyle().Foreground(c("245")),
		hintKey:      r.NewStyle().Foreground(c("111")),
	}
}

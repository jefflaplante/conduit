package configui

import tea "github.com/charmbracelet/bubbletea"

// Program wraps the editor as a full-screen tea.Model that quits when the
// user leaves it.
type Program struct{ Model }

// Init loads the config.
func (p Program) Init() tea.Cmd { return p.Model.Init() }

// Update forwards to the editor.
func (p Program) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	m, cmd := p.Model.Update(msg)
	p.Model = m
	if m.Done() {
		return p, tea.Quit
	}
	return p, cmd
}

// View renders the editor.
func (p Program) View() string { return p.Model.View() }

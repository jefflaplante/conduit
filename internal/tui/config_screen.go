package tui

import (
	tea "github.com/charmbracelet/bubbletea"

	"conduit/internal/configui"
)

// ConfigEditing is implemented by a GatewayClient that may edit the
// gateway's config: the in-process client behind the SSH TUI. The
// WebSocket client does not implement it; a remote TUI has no config
// screen.
type ConfigEditing interface {
	// ConfigBackend returns the editor's backend, or nil when the gateway
	// cannot offer one.
	ConfigBackend() configui.Backend
}

// ConfigCommand opens the config editor.
const ConfigCommand = "/config"

const configUnavailable = "The config editor runs in the gateway's own terminal UI (over SSH), or on the gateway's host with `conduit config edit`. This client is connected over WebSocket, which cannot change the config."

// openConfigEditor starts the full-screen config editor over the chat.
func (m *Model) openConfigEditor() tea.Cmd {
	ce, ok := m.client.(ConfigEditing)
	if !ok || ce.ConfigBackend() == nil {
		if s := m.activeSession(); s != nil {
			s.Chat.AddMessage("system", configUnavailable)
		}
		return nil
	}
	ed := configui.New(ce.ConfigBackend(), m.config.Renderer)
	ed, _ = ed.Update(tea.WindowSizeMsg{Width: m.width, Height: m.height})
	m.configEditor = &ed
	return ed.Init()
}

// updateConfigEditor routes a message to the open editor. handled is
// false for messages the chat underneath still needs (streams, tool
// events), which keep arriving while the editor is open.
func (m *Model) updateConfigEditor(msg tea.Msg) (cmd tea.Cmd, handled bool) {
	switch msg.(type) {
	case tea.KeyMsg, configui.Msg:
		handled = true
	case tea.WindowSizeMsg:
	default:
		return nil, false
	}
	ed, cmd := m.configEditor.Update(msg)
	if ed.Done() {
		m.configEditor = nil
		return nil, handled
	}
	m.configEditor = &ed
	return cmd, handled
}

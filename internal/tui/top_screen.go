package tui

import (
	tea "github.com/charmbracelet/bubbletea"

	"conduit/internal/topui"
)

// TopWatching is implemented by a GatewayClient that can show the
// gateway's live figures: the in-process client behind the SSH TUI.
type TopWatching interface {
	// TopSource returns the figures' source, or nil when there is none.
	TopSource() topui.Source
}

// TopCommand opens the monitor (`conduit top`) over the chat.
const TopCommand = "/top"

const topUnavailable = "The live monitor runs in the gateway's own terminal UI (over SSH), or on the gateway's host with `conduit top`. This client is connected over WebSocket, which does not carry it."

func (m *Model) openTop() tea.Cmd {
	tw, ok := m.client.(TopWatching)
	if !ok || tw.TopSource() == nil {
		if s := m.activeSession(); s != nil {
			s.Chat.AddMessage("system", topUnavailable)
		}
		return nil
	}
	tm := topui.New(tw.TopSource(), m.config.Renderer, topui.Options{})
	tm, _ = tm.Update(tea.WindowSizeMsg{Width: m.width, Height: m.height})
	m.top = &tm
	return tm.Init()
}

// updateTop routes a message to the open monitor; see updateConfigEditor.
func (m *Model) updateTop(msg tea.Msg) (cmd tea.Cmd, handled bool) {
	switch msg.(type) {
	case tea.KeyMsg, topui.Msg:
		handled = true
	case tea.WindowSizeMsg:
	default:
		return nil, false
	}
	tm, cmd := m.top.Update(msg)
	if tm.Done() {
		m.top = nil
		return nil, handled
	}
	m.top = &tm
	return cmd, handled
}

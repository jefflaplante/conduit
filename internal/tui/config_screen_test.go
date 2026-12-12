package tui

import (
	"context"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"conduit/internal/configui"
)

type stubConfigBackend struct{}

func (stubConfigBackend) Snapshot(context.Context) (*configui.Snapshot, error) {
	return &configui.Snapshot{
		Path: "config.json", Source: "test",
		Raw:       map[string]interface{}{"port": 19999.0},
		Effective: map[string]interface{}{"port": 19999.0},
	}, nil
}

func (stubConfigBackend) Plan(context.Context, map[string]interface{}) (*configui.Result, error) {
	return &configui.Result{}, nil
}

func (stubConfigBackend) Apply(context.Context, map[string]interface{}) (*configui.Result, error) {
	return &configui.Result{}, nil
}

type configClient struct {
	GatewayClient
	backend configui.Backend
}

func (c configClient) ConfigBackend() configui.Backend { return c.backend }

func typeLine(m Model, text string) (Model, tea.Cmd) {
	m.input.SetValue(text)
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	return next.(Model), cmd
}

func TestConfigCommandOpensEditor(t *testing.T) {
	m := NewModel(ModelConfig{Client: configClient{backend: stubConfigBackend{}}})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	m = next.(Model)

	m, cmd := typeLine(m, ConfigCommand)
	if m.configEditor == nil || cmd == nil {
		t.Fatal("/config did not open the editor")
	}
	next, _ = m.Update(cmd()) // the snapshot
	m = next.(Model)
	if v := m.View(); !strings.Contains(v, "Conduit config") || !strings.Contains(v, "General") {
		t.Errorf("editor view:\n%s", v)
	}

	// A stream message still reaches the chat underneath.
	next, _ = m.Update(StreamDeltaMsg{Delta: "hello"})
	m = next.(Model)
	if m.configEditor == nil {
		t.Fatal("a stream message closed the editor")
	}

	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = next.(Model)
	if m.configEditor != nil {
		t.Error("esc did not close the editor")
	}
	if m.quitting {
		t.Error("closing the editor quit the TUI")
	}
}

func TestConfigCommandWithoutBackend(t *testing.T) {
	m := NewModel(ModelConfig{Client: configClient{}})
	m, _ = typeLine(m, ConfigCommand)
	if m.configEditor != nil {
		t.Fatal("editor opened without a backend")
	}
	msgs := m.sessions[0].Chat.Messages
	if len(msgs) == 0 || !strings.Contains(msgs[len(msgs)-1].Content, "conduit config edit") {
		t.Errorf("no explanation shown: %+v", msgs)
	}
}

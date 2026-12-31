package tui

import (
	"context"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"conduit/internal/top"
	"conduit/internal/topui"
)

type stubTop struct{}

func (stubTop) Snapshot(context.Context) (top.Snapshot, error) {
	return top.Snapshot{Turns: []top.Turn{{ID: "t", Session: "s", Name: "Acme"}}}, nil
}
func (stubTop) Stop(context.Context, string, string) (int, error) { return 0, nil }
func (stubTop) Failure(context.Context, top.FailureRequest) (top.JobFailure, error) {
	return top.JobFailure{}, nil
}
func (stubTop) Job(context.Context, top.JobRequest) (top.Job, error) { return top.Job{}, nil }

func (stubTop) File(context.Context, top.FileRequest) ([]top.File, error) { return nil, nil }
func (stubTop) Fix(context.Context, top.FixRequest) (top.FixResult, error) {
	return top.FixResult{}, nil
}
func (stubTop) Skill(context.Context, top.SkillRequest) ([]top.Skill, error) {
	return nil, nil
}
func (stubTop) AI(context.Context, top.AIRequest) ([]top.AIEntry, error) { return nil, nil }

type topClient struct {
	GatewayClient
	src topui.Source
}

func (c topClient) TopSource() topui.Source { return c.src }

func TestTopCommand(t *testing.T) {
	m := NewModel(ModelConfig{Client: topClient{src: stubTop{}}})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	m = next.(Model)
	m, cmd := typeLine(m, TopCommand)
	if m.top == nil || cmd == nil {
		t.Fatal("/top did not open")
	}
	next, _ = m.Update(cmd())
	m = next.(Model)
	if v := m.View(); !strings.Contains(v, "conduit top") || !strings.Contains(v, "Acme") {
		t.Errorf("screen:\n%s", v)
	}
	next, _ = m.Update(StreamDeltaMsg{Delta: "hello"}) // the chat goes on underneath
	m = next.(Model)
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
	m = next.(Model)
	if m.top != nil || m.quitting {
		t.Error("q must close the monitor and leave the chat open")
	}

	m = NewModel(ModelConfig{Client: topClient{}})
	if m, _ = typeLine(m, TopCommand); m.top != nil {
		t.Error("opened with nothing to show")
	}
}

package main

import (
	"errors"
	"fmt"
	"os"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/spf13/cobra"

	"conduit/internal/configui"
)

// configEditCmd is `conduit config edit`: the full-screen config editor
// on the config file itself.
func configEditCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "edit",
		Short: "Edit the config file in a full-screen form",
		Long: `Opens the config file in a form: sections on the left, each section's
settings in a grid with switches and dropdowns, and help for the selected
setting on the right. Press s to review the changes key by key; nothing is
written until you save there.

A save is your hand edit and 'conduit config accept' in one step: the file
is validated exactly as at startup, replaced atomically (the previous
content is kept as <file>.bak) and recorded as the approved config. It
takes effect when the gateway next starts. Secrets are never shown and are
set only as ${VAR} references.

Every key can be edited here, including the ones a running gateway refuses
to change (tool_policy, home safety, retention). For that reason it refuses
to run from inside the agent's own tools, like 'config accept'. To change
the keys that apply without a restart on a running gateway, use /config in
the gateway's terminal UI instead.`,
		Example: `  conduit --config ~/app/config.json config edit`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runConfigEdit(cfgFile, acceptStateDir(cfgFile), agentShellReason(), stdinIsTerminal())
		},
	}
}

func runConfigEdit(path, stateDir, agentShell string, interactive bool) error {
	if agentShell != "" {
		return fmt.Errorf("refusing to edit the config from inside the gateway's own tools (%s); run it yourself in a terminal", agentShell)
	}
	if !interactive {
		return errors.New("config edit needs a terminal")
	}
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("config file: %w", err)
	}
	backend := &configui.FileBackend{Path: path, StateDir: stateDir}
	_, err := tea.NewProgram(configui.Program{Model: configui.New(backend, nil)}, tea.WithAltScreen()).Run()
	return err
}

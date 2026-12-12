package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/spf13/cobra"

	"conduit/internal/configui"
	"conduit/internal/settings"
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
	backend := &configui.FileBackend{Path: path, StateDir: stateDir, Lock: settingsFileLock(path)}
	_, err := tea.NewProgram(configui.Program{Model: configui.New(backend, nil)}, tea.WithAltScreen()).Run()
	return err
}

// settingsFileLock returns the file editor's lock for keys a runtime
// setting overrides: the database wins for them, so an edit in the file
// would change nothing. nil when there are no stored settings.
func settingsFileLock(path string) func([]string) string {
	env, err := openSettings(path, false)
	if err != nil {
		return nil
	}
	defer env.close()
	rows, err := env.rows(context.Background())
	if err != nil || len(rows) == 0 {
		return nil
	}
	res, err := settings.Overlay(env.file, rows)
	if err != nil || len(res.Applied) == 0 {
		return nil
	}
	var stored [][]string
	for _, r := range res.Applied {
		stored = append(stored, r.Path)
	}
	return func(p []string) string {
		for _, s := range stored {
			// The key itself, one below it, or one above it.
			n := len(s)
			if len(p) < n {
				n = len(p)
			}
			same := true
			for i := 0; i < n; i++ {
				if p[i] != s[i] {
					same = false
					break
				}
			}
			if same {
				return "A runtime setting in the gateway database overrides " + settings.FormatKey(s) +
					", so an edit here would have no effect. Change it with `conduit settings set`, or drop the stored value with `conduit settings unset`."
			}
		}
		return ""
	}
}

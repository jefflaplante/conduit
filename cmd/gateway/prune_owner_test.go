package main

import (
	"strings"
	"testing"

	"conduit/internal/config"
)

// `token prune --yes` and `pairing prune --yes` never delete from the
// agent's tool shell (best effort: the Bash tool sets CONDUIT_TOOL_SHELL).
func TestOwnerPrune_RefusedUnderToolShell(t *testing.T) {
	t.Setenv(config.ToolShellEnv, "1")
	for _, task := range []string{"tokens_prune", "pairings_prune"} {
		cmd := newOwnerPruneCmd(task, "s", "l")
		cmd.SetArgs([]string{"--yes"})
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "tool shell") {
			t.Errorf("%s --yes under the tool shell: %v", task, err)
		}
	}
}

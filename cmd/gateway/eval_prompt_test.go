package main

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"

	"conduit/internal/prompteval"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The capture is taken from a real run of this binary, and every built-in
// case can be answered with valid calls of the tools it holds.
func TestPromptCapture_ThisBuild(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and starts the gateway")
	}
	bin := filepath.Join(t.TempDir(), "conduit")
	out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput()
	require.NoError(t, err, string(out))

	capture := func() *prompteval.Capture {
		c, err := prompteval.RunCapture(context.Background(), prompteval.CaptureOptions{Binary: bin, Label: "test"})
		require.NoError(t, err)
		return c
	}
	c := capture()
	assert.False(t, c.ClockInSystem(), "the clock must stay out of the cached prefix")
	assert.Contains(t, c.UserPrefix, "{{clock}}")
	assert.Contains(t, c.System, "{{model}}")
	assert.Contains(t, c.System, "staging service listens on port 19999")
	assert.NotContains(t, c.System, "conduit-prompt-capture-", "the throwaway directory leaked in")
	assert.Equal(t, c.Hash(), capture().Hash(), "two captures of one build must be equal")

	// A binary must be able to capture itself: the inner gateway then has a
	// conduit process as its parent, which some commands refuse.
	self := filepath.Join(t.TempDir(), "self.json")
	cmd := exec.Command(bin, "eval", "prompt", "capture", "--label", "test", "--out", self)
	cmd.Dir = t.TempDir()
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	own, err := prompteval.LoadCapture(self)
	require.NoError(t, err)
	assert.Equal(t, c.Hash(), own.Hash())

	turns, err := prompteval.LoadIdealTurns("../../internal/prompteval/testdata/ideal.yaml")
	require.NoError(t, err)
	for id, turn := range turns {
		assert.Empty(t, turn.CheckCalls(c), id)
	}
	cases, err := prompteval.LoadCases("")
	require.NoError(t, err)

	// The same tools on demand: named in one tool, a fraction of the text,
	// and every case can still be asked and answered.
	od, err := prompteval.RunCapture(context.Background(), prompteval.CaptureOptions{Binary: bin, Label: "test", OnDemand: true})
	require.NoError(t, err)
	assert.Less(t, od.ToolChars(), c.ToolChars()*6/10)
	assert.Greater(t, len(c.Tools), 180)
	assert.Less(t, len(od.Tools), 40)
	for id, turn := range turns {
		assert.Empty(t, turn.CheckCalls(od), id)
	}
	_, skipped := prompteval.Answerable(cases, []*prompteval.Capture{c, od})
	assert.Empty(t, skipped)

	// Without plugins the plugin cases are left out.
	none, err := prompteval.RunCapture(context.Background(), prompteval.CaptureOptions{Binary: bin, Label: "test", Plugins: prompteval.PluginsNone})
	require.NoError(t, err)
	assert.Less(t, len(none.Tools), 30)
	left, skipped := prompteval.Answerable(cases, []*prompteval.Capture{none})
	assert.NotEmpty(t, left)
	for _, sk := range skipped {
		assert.Equal(t, "plugins", sk.Category)
	}
	assert.NotEmpty(t, skipped)
}

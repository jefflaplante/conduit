package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// A screen that asks every second must not read the config every second: a
// warning printed while reading it would land on the screen.
func TestTopClientReadsTheConfigOnce(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("CONDUIT_DATA_DIR", dir)
	t.Setenv("CONDUIT_TOKEN", "")
	old := cfgFile
	t.Cleanup(func() { cfgFile = old })
	cfgFile = filepath.Join(dir, "config.json")
	conf := `{"port":19999,"database":{"path":"` + dir + `/gateway.db"},"channels":[],
		"tools":{"enabled_tools":["Read"],"max_tool_chains":5,"sandbox":{"workspace_dir":"` + dir + `","allowed_paths":["` + dir + `"]}}}`
	require.NoError(t, os.WriteFile(cfgFile, []byte(conf), 0o600))

	r, w, err := os.Pipe()
	require.NoError(t, err)
	stderr := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = stderr }()

	c := &topClient{cmd: &cobra.Command{}}
	c.candidates()
	require.Equal(t, 19999, c.httpPort())
	_, _ = w.WriteString("|")
	for range 3 {
		_, err := c.Snapshot(context.Background())
		require.Error(t, err)
	}
	require.NoError(t, w.Close())
	buf := make([]byte, 1<<16)
	n, _ := r.Read(buf)
	out := string(buf[:n])
	require.Contains(t, out, "max_tool_chains")
	require.Equal(t, "|", out[len(out)-1:], out)
}

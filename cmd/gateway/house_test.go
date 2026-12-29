package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/house"
)

func TestWriteHouses(t *testing.T) {
	files := house.NewFiles(t.TempDir())
	var out bytes.Buffer
	if err := writeHouses(&out, files, false); err != nil || !strings.Contains(out.String(), "No house plan") {
		t.Fatalf("empty: %q %v", out.String(), err)
	}
	if _, err := files.Import("home", "../../internal/house/testdata/sample.json"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(files.Dir(), "bad.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, asJSON := range []bool{false, true} {
		out.Reset()
		if err := writeHouses(&out, files, asJSON); err != nil {
			t.Fatal(err)
		}
		s := out.String()
		// Counts only: no room or floor name.
		if !strings.Contains(s, "home") || !strings.Contains(s, "format must be") || strings.Contains(s, "Den") || strings.Contains(s, "Ground") {
			t.Errorf("json=%v: %s", asJSON, s)
		}
	}
}

func TestHouseChangesRefusedInTheAgentsShell(t *testing.T) {
	t.Setenv("CONDUIT_TOOL_SHELL", "1")
	for _, args := range [][]string{{"import", "x.json"}, {"remove", "home"}} {
		cmd := HouseRootCmd()
		cmd.SetArgs(args)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "agent's shell") {
			t.Errorf("%v: %v", args, err)
		}
	}
}

// --database without a config file names no data directory.
func TestHouseNeedsTheConfigFile(t *testing.T) {
	flag := rootCmd.PersistentFlags().Lookup("database")
	oldCfg, oldDB, oldChanged := cfgFile, dbPath, flag.Changed
	t.Cleanup(func() { cfgFile, dbPath, flag.Changed = oldCfg, oldDB, oldChanged })
	cfgFile, dbPath, flag.Changed = filepath.Join(t.TempDir(), "none.json"), filepath.Join(t.TempDir(), "g.db"), true
	if _, err := openHouseFiles(); err == nil || !strings.Contains(err.Error(), "--config") {
		t.Fatalf("err = %v", err)
	}
}

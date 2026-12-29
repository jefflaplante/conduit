package main

import (
	"strings"
	"testing"
)

func TestCamerasProbe_RefusedInAgentShell(t *testing.T) {
	cmd := camerasProbeCmd(func() string { return "synthetic reason" })
	cmd.SetArgs(nil)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "synthetic reason") {
		t.Fatalf("err = %v, want a refusal", err)
	}
}

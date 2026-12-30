package plugins

import (
	"os"
	"slices"
	"testing"

	"conduit/internal/config"
)

// Only the gateway's own binary is told where the control socket is.
func TestControlSocketForOwnBinaryOnly(t *testing.T) {
	SetControlSocket("/run/acme/gw.sock")
	t.Cleanup(func() { SetControlSocket("") })
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	want := EnvControlSocket + "=/run/acme/gw.sock"
	for path, told := range map[string]bool{self: true, "/bin/sh": false} {
		r := runner{entry: config.PluginEntry{Name: "acme", Path: path}}
		if got := slices.Contains(r.env(), want); got != told {
			t.Errorf("%s: told = %v, want %v", path, got, told)
		}
	}
	member := runner{entry: config.PluginEntry{Name: "acme", Path: self}, member: "m_rex", dataDir: "/d", tmpDir: "/t"}
	if slices.Contains(member.env(), want) {
		t.Error("a member's own instance was told where the control socket is")
	}
}

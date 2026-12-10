package main

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"conduit/internal/datadir"
	"conduit/internal/members"
)

// `conduit member add` writes the registry under the data dir (0600), list
// shows it, and the pairing check accepts only an enabled member.
func TestMemberCLI_AddListCheck(t *testing.T) {
	root := t.TempDir()
	t.Setenv(datadir.EnvVar, root)
	oldCfg := cfgFile
	cfgFile = ""
	t.Cleanup(func() { cfgFile = oldCfg })

	run := func(args ...string) (string, error) {
		cmd := MemberRootCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return out.String(), err
	}
	if out, err := run("list"); err != nil || !strings.Contains(out, "No members") {
		t.Fatalf("list on an empty install: %q %v", out, err)
	}
	if _, err := os.Stat(members.Dir(root)); !os.IsNotExist(err) {
		t.Fatal("list created the members directory")
	}
	if _, err := run("add", "ana", "--name", "Ana"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(members.Path(root))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("registry: %v %v", info, err)
	}
	if out, _ := run("list"); !strings.Contains(out, "m_ana") || !strings.Contains(out, "enabled") {
		t.Fatalf("list = %q", out)
	}
	if _, err := run("add", "ana"); err == nil {
		t.Fatal("duplicate add accepted")
	}
	if err := checkActiveMember("m_ana"); err != nil {
		t.Fatal(err)
	}
	if err := checkActiveMember("m_bo"); err == nil {
		t.Fatal("an unknown member passed the pairing check")
	}
	if _, err := run("enable", "bo"); err == nil {
		t.Fatal("enable of an unknown member succeeded")
	}

	// Review M1: memory is on by default, --no-memory adds without it,
	// and `set --memory` flips it without deleting anything.
	memoryOf := func(id string) bool {
		f, err := members.Load(members.Path(root))
		if err != nil {
			t.Fatal(err)
		}
		m, _ := f.Get(id)
		return m.Limits.Memory
	}
	if !memoryOf("m_ana") {
		t.Fatal("member add did not turn memory on")
	}
	if _, err := run("add", "bo", "--no-memory"); err != nil {
		t.Fatal(err)
	}
	if memoryOf("m_bo") {
		t.Fatal("--no-memory member has memory")
	}
	out, err := run("set", "ana", "--memory", "off")
	if err != nil || !strings.Contains(out, "Nothing was deleted") || memoryOf("m_ana") {
		t.Fatalf("set --memory off: %q %v", out, err)
	}
	if _, err := run("set", "bo", "--memory", "on"); err != nil || !memoryOf("m_bo") {
		t.Fatalf("set --memory on: %v", err)
	}
	if _, err := run("set", "bo", "--memory", "maybe"); err == nil {
		t.Fatal("set --memory accepted a bad value")
	}
	if out, _ := run("list"); !strings.Contains(out, "MEMORY") {
		t.Fatalf("list = %q", out)
	}
}

// Phase 3: sharing is on by default, --no-sharing adds without it, `set
// --sharing` flips it; the household settings and published notes are
// managed from the CLI.
func TestMemberCLI_Sharing(t *testing.T) {
	root := t.TempDir()
	t.Setenv(datadir.EnvVar, root)
	oldCfg := cfgFile
	cfgFile = ""
	t.Cleanup(func() { cfgFile = oldCfg })
	run := func(args ...string) (string, error) {
		cmd := MemberRootCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetIn(strings.NewReader("Trash day is Monday.\n"))
		cmd.SetArgs(args)
		err := cmd.Execute()
		return out.String(), err
	}
	sharingOf := func(id string) bool {
		f, err := members.Load(members.Path(root))
		if err != nil {
			t.Fatal(err)
		}
		m, _ := f.Get(id)
		return m.Limits.Sharing
	}
	if _, err := run("add", "ana"); err != nil || !sharingOf("m_ana") {
		t.Fatalf("add: sharing not on: %v", err)
	}
	if _, err := run("add", "bo", "--no-sharing"); err != nil || sharingOf("m_bo") {
		t.Fatalf("--no-sharing: %v", err)
	}
	if out, err := run("set", "ana", "--sharing", "off"); err != nil || sharingOf("m_ana") || !strings.Contains(out, "Nothing was deleted") {
		t.Fatalf("set --sharing off: %q %v", out, err)
	}
	if _, err := run("set", "ana"); err == nil {
		t.Fatal("set without a setting accepted")
	}
	if _, err := run("set", "ana", "--sharing", "maybe"); err == nil {
		t.Fatal("bad --sharing accepted")
	}
	if out, _ := run("list"); !strings.Contains(out, "SHARING") {
		t.Fatalf("list = %q", out)
	}
	out, err := run("household", "--member-names", "off", "--owner-name", "Rex")
	if err != nil || !strings.Contains(out, "member names visible:  off") || !strings.Contains(out, "relay between members: off") ||
		!strings.Contains(out, "owner name:            Rex") {
		t.Fatalf("household: %q %v", out, err)
	}
	if _, err := run("household", "--relay-owner", "sometimes"); err == nil {
		t.Fatal("bad --relay-owner accepted")
	}
	if out, _ := run("household", "show"); !strings.Contains(out, "No household notes") {
		t.Fatalf("show (none): %q", out)
	}
	if _, err := run("household", "publish"); err == nil {
		t.Fatal("publish without --file or --clear accepted")
	}
	if _, err := run("household", "publish", "--file", "-"); err != nil {
		t.Fatal(err)
	}
	if out, _ := run("household", "show"); !strings.Contains(out, "Trash day is Monday.") {
		t.Fatalf("show: %q", out)
	}
	if out, err := run("household", "usage"); err != nil || !strings.Contains(out, "empty") {
		t.Fatalf("usage with no items: %q %v", out, err)
	}
	if _, err := run("household", "publish", "--clear"); err != nil {
		t.Fatal(err)
	}
	if out, _ := run("household", "show"); !strings.Contains(out, "No household notes") {
		t.Fatalf("show after clear: %q", out)
	}
}

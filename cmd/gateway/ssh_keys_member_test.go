package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gossh "golang.org/x/crypto/ssh"

	"conduit/internal/datadir"
	internalssh "conduit/internal/ssh"
)

func testPublicKey(t *testing.T) (line, fingerprint string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k, err := gossh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(gossh.MarshalAuthorizedKey(k))), gossh.FingerprintSHA256(k)
}

func TestSSHKeysOfMembers(t *testing.T) {
	root := t.TempDir()
	t.Setenv(datadir.EnvVar, root)
	t.Setenv("CONDUIT_TOOL_SHELL", "")
	oldCfg, oldDir := cfgFile, internalssh.DataDirConfig
	cfgFile, internalssh.DataDirConfig = "", ""
	t.Cleanup(func() { cfgFile, internalssh.DataDirConfig, sshKeyMember = oldCfg, oldDir, "" })
	member := func(args ...string) string {
		t.Helper()
		cmd := MemberRootCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatal(args, err)
		}
		return out.String()
	}
	add := func(who, key string) error {
		sshKeyMember = who
		defer func() { sshKeyMember = "" }()
		return sshKeysAddCmd.RunE(sshKeysAddCmd, []string{key})
	}
	ownerFile, memberFile := filepath.Join(root, "authorized_keys"), filepath.Join(root, "members", internalssh.MemberKeysFile)
	ownKey, _ := testPublicKey(t)
	aliceKey, aliceFP := testPublicKey(t)
	bobKey, _ := testPublicKey(t)

	if err := add("m_alice", aliceKey); err == nil {
		t.Fatal("a key for somebody who is not a member was added")
	}
	member("add", "alice")
	member("add", "bob")
	if err := add("", ownKey); err != nil {
		t.Fatal(err)
	}
	if err := add("m_alice", aliceKey); err != nil {
		t.Fatal(err)
	}
	if err := add("m_bob", bobKey); err != nil {
		t.Fatal(err)
	}
	if err := add("m_alice", ownKey); err == nil {
		t.Error("the owner's key became a member's")
	}
	if err := add("", aliceKey); err == nil {
		t.Error("a member's key became the owner's")
	}
	if data, _ := os.ReadFile(ownerFile); strings.Contains(string(data), strings.Fields(aliceKey)[1]) {
		t.Error("the member's key is in the owner's file")
	}
	t.Setenv("CONDUIT_TOOL_SHELL", "1")
	other, _ := testPublicKey(t)
	if err := add("m_alice", other); err == nil {
		t.Error("added from the agent's shell")
	}
	t.Setenv("CONDUIT_TOOL_SHELL", "")

	if err := sshKeysRemoveCmd.RunE(sshKeysRemoveCmd, []string{aliceFP}); err != nil {
		t.Fatal(err)
	}
	if keys, _ := internalssh.LoadMemberKeys(memberFile); len(keys) != 1 || keys[0].Principal != "m_bob" {
		t.Fatalf("after ssh-keys remove: %+v", keys)
	}
	// What disable and remove both do. The tokens and pairings need a
	// config file, which this test has not: the keys must go all the same.
	var out bytes.Buffer
	if err := revokeMemberAccess(&out, "m_bob"); err == nil || !strings.Contains(out.String(), "Removed 1 SSH key") {
		t.Errorf("revoke said %q, %v", out.String(), err)
	}
	if keys, _ := internalssh.LoadMemberKeys(memberFile); len(keys) != 0 {
		t.Errorf("after the revoke: %+v", keys)
	}
	if owned, err := internalssh.LoadAuthorizedKeys(ownerFile); err != nil || len(owned) != 1 {
		t.Errorf("the owner's keys changed: %v %v", owned, err)
	}
}

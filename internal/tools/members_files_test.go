package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/config"
	"conduit/internal/principal"
	"conduit/internal/sandbox"
	"conduit/internal/tools/core"
	"conduit/internal/tools/types"
)

// Review M2: <data_dir>/members is off limits to the owner's file tools in
// code, whatever allowed_paths says, and to Bash as a best-effort tripwire.
func membersFilesFixture(t *testing.T) (*Registry, string, string) {
	t.Helper()
	registry, tempDir := setupTestRegistry(t, "workspace", "sandbox")
	dataDir := filepath.Join(tempDir, "data") // inside allowed_paths
	note := filepath.Join(dataDir, "members", "m_ana", "notes", "secret.md")
	if err := os.MkdirAll(filepath.Dir(note), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(note, []byte("CANARY-MEMBER-ANA"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(tempDir, "sandbox", "innocent")
	if err := os.Symlink(filepath.Join(dataDir, "members"), link); err != nil {
		t.Fatal(err)
	}
	sandbox.DenyTree(filepath.Join(dataDir, "members"))
	t.Cleanup(sandbox.ResetDenied)
	return registry, dataDir, note
}

func TestFileToolsRefuseMemberFiles(t *testing.T) {
	registry, dataDir, note := membersFilesFixture(t)
	ctx := principal.With(context.Background(), principal.Owner)
	viaLink := filepath.Join(filepath.Dir(dataDir), "sandbox", "innocent", "m_ana", "notes", "secret.md")
	rel := filepath.Join("..", "data", "members", "m_ana", "notes", "secret.md")
	// Errors may echo the path the caller gave; content must never come
	// back, and listings must never name the member's files.
	leaked := func(v interface{}) bool {
		raw, _ := json.Marshal(v)
		return strings.Contains(string(raw), "CANARY-MEMBER")
	}
	listed := func(v interface{}) bool {
		raw, _ := json.Marshal(v)
		return leaked(v) || strings.Contains(string(raw), "secret.md") || strings.Contains(string(raw), "m_ana")
	}
	read := &ReadFileTool{registry: registry}
	write := &WriteFileTool{registry: registry}
	list := &ListFilesTool{registry: registry}
	cfg := &config.Config{}
	cfg.Tools.Sandbox = registry.sandboxCfg
	edit := core.NewEditTool(&types.ToolServices{ConfigMgr: cfg})
	for _, p := range []string{note, viaLink, rel} {
		if res, _ := read.Execute(ctx, map[string]interface{}{"path": p}); res.Success || leaked(res) {
			t.Errorf("Read %s: %+v", p, res)
		}
		if res, _ := write.Execute(ctx, map[string]interface{}{"path": p, "content": "pwned"}); res.Success {
			t.Errorf("Write %s succeeded", p)
		}
		if res, _ := edit.Execute(ctx, map[string]interface{}{"path": p, "old_string": "CANARY", "new_string": "x"}); res.Success {
			t.Errorf("Edit %s succeeded", p)
		}
	}
	if res, _ := list.Execute(ctx, map[string]interface{}{"path": filepath.Join(dataDir, "members")}); res.Success || listed(res) {
		t.Errorf("Glob of the members dir: %+v", res)
	}
	// Listing or globbing the data dir never names the members tree.
	if res, _ := list.Execute(ctx, map[string]interface{}{"path": dataDir}); strings.Contains(res.Content, "members") || listed(res) {
		t.Errorf("listing the data dir: %+v", res)
	}
	if res, _ := list.Execute(ctx, map[string]interface{}{"path": dataDir, "pattern": "**/*.md"}); listed(res) {
		t.Errorf("glob of the data dir: %+v", res)
	}
	if b, _ := os.ReadFile(note); string(b) != "CANARY-MEMBER-ANA" {
		t.Fatalf("member note changed: %q", b)
	}
	if err := sandbox.CheckWrite(note); err == nil {
		t.Fatal("CheckWrite (scp_download, Write) accepts a member file")
	}
	if _, err := sandbox.FromConfig(registry.sandboxCfg).Resolve(viaLink); err == nil {
		t.Fatal("Resolve (Read, Image, scp_upload) accepts a member file through a link")
	}
}

func TestBashRefusesMemberFiles(t *testing.T) {
	registry, dataDir, note := membersFilesFixture(t)
	membersDir := filepath.Join(dataDir, "members")
	for _, c := range []struct{ cmd, cwd string }{
		{"cat " + note, ""},
		{"cat '" + membersDir + "'/m_ana/profile.md", ""},
		{"ls data/members", filepath.Dir(dataDir)},
		{"grep -r x members", dataDir},
		{"cat notes/secret.md", filepath.Join(membersDir, "m_ana")},
		{"tar czf /tmp/x.tgz ~/whatever/members/m_ana", ""},
		{"sqlite3 " + filepath.Join(membersDir, "m_ana", "brain.db") + " .dump", ""},
	} {
		cwd := c.cwd
		if cwd == "" {
			cwd = registry.sandboxCfg.WorkspaceDir
		}
		if why := protectedPathDenial(c.cmd, cwd); why == "" {
			t.Errorf("Bash allowed %q in %s", c.cmd, cwd)
		}
	}
	for _, ok := range []string{"ls", "cat README.md", "echo team members"} {
		if why := protectedPathDenial(ok, registry.sandboxCfg.WorkspaceDir); why != "" {
			t.Errorf("Bash refused %q: %s", ok, why)
		}
	}
	tool := &ExecTool{registry: registry}
	res, err := tool.Execute(context.Background(), map[string]interface{}{"command": "cat " + note})
	if err != nil {
		t.Fatal(err)
	}
	if res.Success || strings.Contains(res.Content, "CANARY") {
		t.Fatalf("Bash read a member file: %+v", res)
	}
}

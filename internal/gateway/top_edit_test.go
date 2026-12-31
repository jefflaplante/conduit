package gateway

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/top"
	"conduit/internal/workspace"
)

func topFileFixture(t *testing.T) (*reloadFixture, string) {
	t.Helper()
	f := newReloadFixture(t)
	dir := t.TempDir()
	f.gw.config.Tools.Sandbox.AllowedPaths = nil // test directories are under /tmp
	f.gw.workspaceContext = workspace.NewWorkspaceContext(dir)
	return f, dir
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestTopFile(t *testing.T) {
	f, dir := topFileFixture(t)
	soul := filepath.Join(dir, "SOUL.md")
	writeFile(t, soul, "# Soul\n")
	ask := func(r top.FileRequest) (top.File, error) {
		t.Helper()
		fs, err := f.gw.TopFile(r, "test")
		if err != nil {
			return top.File{}, err
		}
		if len(fs) != 1 {
			t.Fatalf("%d files", len(fs))
		}
		return fs[0], nil
	}
	list, err := f.gw.TopFile(top.FileRequest{Action: top.EditList}, "test")
	if err != nil || len(list) != len(workspace.DefaultCoreFiles) {
		t.Fatalf("list: %v %v", list, err)
	}
	for _, x := range list {
		if x.Text != "" || x.Missing != (x.Name != "SOUL.md") {
			t.Errorf("in the list: %+v", x)
		}
	}

	got, err := ask(top.FileRequest{Action: top.EditGet, Name: "SOUL.md"})
	if err != nil || got.Text != "# Soul\n" || got.Rev == "" {
		t.Fatalf("get: %+v %v", got, err)
	}
	saved, err := ask(top.FileRequest{Action: top.EditSave, Name: "SOUL.md", Text: "# New\n", Rev: got.Rev})
	if err != nil || saved.Conflict || saved.Rev == got.Rev {
		t.Fatalf("save: %+v %v", saved, err)
	}
	if b, _ := os.ReadFile(soul); string(b) != "# New\n" {
		t.Errorf("on disk: %q", b)
	}
	if b, _ := os.ReadFile(soul + ".bak"); string(b) != "# Soul\n" {
		t.Errorf("the version before: %q", b)
	}

	// The agent wrote in between: nothing is lost.
	writeFile(t, soul, "# The agent's\n")
	c, err := ask(top.FileRequest{Action: top.EditSave, Name: "SOUL.md", Text: "mine", Rev: saved.Rev})
	if err != nil || !c.Conflict || c.Rev == saved.Rev || c.Text != "" {
		t.Fatalf("conflict: %+v %v", c, err)
	}
	if b, _ := os.ReadFile(soul); string(b) != "# The agent's\n" {
		t.Errorf("overwritten: %q", b)
	}
	if n, err := ask(top.FileRequest{Action: top.EditSave, Name: "SOUL.md", Text: "mine", Rev: c.Rev}); err != nil || n.Conflict {
		t.Errorf("save after the conflict: %+v %v", n, err)
	}

	// A new file, but not over one that has come to be.
	if n, err := ask(top.FileRequest{Action: top.EditSave, Name: "TOOLS.md", Text: "tools"}); err != nil || n.Missing || n.Conflict {
		t.Errorf("new: %+v %v", n, err)
	}
	if n, _ := ask(top.FileRequest{Action: top.EditSave, Name: "TOOLS.md", Text: "again"}); !n.Conflict {
		t.Error("a new file replaced one that was there")
	}

	secret := filepath.Join(t.TempDir(), "secret")
	writeFile(t, secret, "not yours")
	if err := os.Symlink(secret, filepath.Join(dir, "USER.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f.path, filepath.Join(dir, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"USER.md", "AGENTS.md"} {
		if n, err := ask(top.FileRequest{Action: top.EditGet, Name: name}); err != nil || n.Problem == "" || n.Text != "" {
			t.Errorf("%s leads out: %+v %v", name, n, err)
		}
		if _, err := ask(top.FileRequest{Action: top.EditSave, Name: name, Text: "x"}); err == nil {
			t.Errorf("%s was written through a link", name)
		}
	}
	for _, name := range []string{"", "NOTES.md", "../config.json", secret, "memory/x.md"} {
		if _, err := ask(top.FileRequest{Action: top.EditGet, Name: name}); err == nil {
			t.Errorf("%q was opened", name)
		}
	}
	for what, text := range map[string]string{"long": strings.Repeat("x", top.MaxFileBytes+1), "NUL": "a\x00b", "not UTF-8": "\xff"} {
		if _, err := ask(top.FileRequest{Action: top.EditSave, Name: "MEMORY.md", Text: text}); err == nil {
			t.Errorf("%s text was saved", what)
		}
	}
	if s := f.logs.String(); strings.Contains(s, "mine") || !strings.Contains(s, "SOUL.md") {
		t.Errorf("log: %s", s)
	}
	f.gw.workspaceContext = nil
	if _, err := f.gw.TopFile(top.FileRequest{Action: top.EditList}, "test"); err == nil {
		t.Error("no workspace")
	}
}

func TestTopAI(t *testing.T) {
	f := newReloadFixture(t)
	t.Setenv("CONDUIT_TEST_ACME_KEY", "acme-secret")
	all := func() map[string]top.AIEntry {
		t.Helper()
		es, err := f.gw.TopAI(top.AIRequest{Action: top.EditList}, "test")
		if err != nil {
			t.Fatal(err)
		}
		assertNoSecret(t, "list", es)
		out := map[string]top.AIEntry{}
		for _, e := range es {
			out[e.Kind+"/"+e.Name] = e
		}
		return out
	}
	do := func(r top.AIRequest) (top.AIEntry, error) {
		t.Helper()
		es, err := f.gw.TopAI(r, "test")
		if err != nil {
			return top.AIEntry{}, err
		}
		assertNoSecret(t, r.Action, es)
		return es[0], nil
	}
	refused := func(what string, r top.AIRequest) {
		t.Helper()
		before := f.file(t)
		if _, err := do(r); err == nil {
			t.Errorf("%s: not refused", what)
		}
		if f.file(t) != before {
			t.Errorf("%s: the file changed", what)
		}
	}
	const prov, alias = top.AIProvider, top.AIAlias

	l := all()
	z := l["provider/z-ai"]
	if !z.Default || z.Key != "${CONDUIT_TEST_ZAI_KEY}" || z.Limit != 2 || z.Problem != "" {
		t.Fatalf("z-ai: %+v", z)
	}
	for k, e := range l {
		if e.Pending {
			t.Errorf("%s waits for a restart before anything changed", k)
		}
	}

	// A field is live at once.
	e, err := do(top.AIRequest{Action: top.EditSave, Kind: prov, Name: "z-ai", Rev: z.Rev, Values: map[string]string{"model": "glm-9", "max_concurrent": "3", "timeout_seconds": ""}})
	if err != nil || e.Model != "glm-9" || e.Limit != 3 || e.Pending || e.Note != "In use from now on." {
		t.Fatalf("edit: %+v %v", e, err)
	}
	if p := findProvider(f.gw.currentConfig().AI.Providers, "z-ai"); p.Model != "glm-9" || p.MaxConcurrent != 3 || p.TimeoutSeconds != 0 {
		t.Errorf("running: %+v", p)
	}
	if s := f.file(t); !strings.Contains(s, "${CONDUIT_TEST_ZAI_KEY}") || !strings.Contains(s, "unknown_future_key") || strings.Contains(s, reloadSecret) {
		t.Errorf("file: %s", s)
	}
	refused("an old form", top.AIRequest{Action: top.EditSave, Kind: prov, Name: "z-ai", Rev: z.Rev, Values: map[string]string{"model": "x"}})
	z = all()["provider/z-ai"]
	refused("a bare key", top.AIRequest{Action: top.EditSave, Kind: prov, Name: "z-ai", Rev: z.Rev, Values: map[string]string{"api_key": "sk-bare-credential"}})
	refused("a word for a number", top.AIRequest{Action: top.EditSave, Kind: prov, Name: "z-ai", Rev: z.Rev, Values: map[string]string{"max_concurrent": "many"}})
	refused("no default", top.AIRequest{Action: top.EditSave, Kind: prov, Name: "z-ai", Rev: z.Rev, Values: map[string]string{"default": "no"}})
	refused("removing the default", top.AIRequest{Action: top.EditRemove, Kind: prov, Name: "z-ai", Rev: z.Rev})

	// An alias is live at once, and /model knows it.
	a, err := do(top.AIRequest{Action: top.EditSave, Kind: alias, New: true, Values: map[string]string{"name": "quick", "model": "z-ai/glm-9"}})
	if err != nil || a.Pending || a.Problem != "" || a.Type != "z-ai" || a.Note != "In use from now on." {
		t.Fatalf("alias: %+v %v", a, err)
	}
	if got := f.gw.getModelAliases()["quick"]; got != "z-ai/glm-9" {
		t.Errorf("the running aliases have %q", got)
	}
	refused("the same alias twice", top.AIRequest{Action: top.EditSave, Kind: alias, New: true, Values: map[string]string{"name": "quick", "model": "z-ai/x"}})
	refused("a bad name", top.AIRequest{Action: top.EditSave, Kind: alias, New: true, Values: map[string]string{"name": "Quick/one", "model": "z-ai/x"}})
	if a, err = do(top.AIRequest{Action: top.EditSave, Kind: alias, Name: "quick", Rev: a.Rev, Values: map[string]string{"model": "z-ai/glm-10"}}); err != nil || a.Model != "z-ai/glm-10" {
		t.Errorf("alias edit: %+v %v", a, err)
	}
	// Conduit's own stay when the first own one comes, and are then the
	// config's: they can go. Without any, Conduit's are back.
	l = all()
	for n := range config.DefaultModelAliases() {
		e := l["alias/"+n]
		if e.Model == "" || e.BuiltIn || e.Pending || !e.Off {
			t.Errorf("%s after the first own alias: %+v", n, e)
		}
		if _, err := do(top.AIRequest{Action: top.EditRemove, Kind: alias, Name: n, Rev: e.Rev}); err != nil {
			t.Error(err)
		}
	}
	if got := f.gw.getModelAliases(); len(got) != 1 {
		t.Errorf("left: %v", got)
	}
	gone, err := do(top.AIRequest{Action: top.EditRemove, Kind: alias, Name: "quick", Rev: a.Rev})
	if err != nil || !strings.Contains(gone.Note, "are back") {
		t.Errorf("last one: %+v %v", gone, err)
	}
	own := all()["alias/haiku"]
	if _, there := f.gw.getModelAliases()["quick"]; there || !own.BuiltIn || own.Pending {
		t.Errorf("after the last one: %+v", own)
	}
	refused("removing a built-in", top.AIRequest{Action: top.EditRemove, Kind: alias, Name: "haiku", Rev: own.Rev})

	// A new provider waits for the restart; one that cannot be built is refused.
	fresh := map[string]string{"name": "acme", "type": "openai", "base_url": "http://127.0.0.1:1/v1", "api_key": "${CONDUIT_TEST_ACME_KEY}", "model": "m1", "routable": "yes", "default": "no"}
	with := func(k, v string) map[string]string {
		m := map[string]string{}
		for a, b := range fresh {
			m[a] = b
		}
		m[k] = v
		return m
	}
	for k, v := range map[string]string{"name": "z-ai", "type": "other", "model": "", "api_key": "sk-bare-credential", "base_url": "not an address"} {
		refused("new provider with "+k+" "+v, top.AIRequest{Action: top.EditSave, Kind: prov, New: true, Values: with(k, v)})
	}
	n, err := do(top.AIRequest{Action: top.EditSave, Kind: prov, New: true, Values: fresh})
	if err != nil || !n.Pending || n.Key != "${CONDUIT_TEST_ACME_KEY}" || !strings.Contains(n.Note, "after a restart") {
		t.Fatalf("new provider: %+v %v", n, err)
	}
	if s := f.file(t); strings.Contains(s, "acme-secret") || !strings.Contains(s, `"acme"`) {
		t.Errorf("file: %s", s)
	}
	if _, err := do(top.AIRequest{Action: top.EditRemove, Kind: prov, Name: "acme", Rev: n.Rev}); err != nil {
		t.Error(err)
	}
	if _, there := all()["provider/acme"]; there || strings.Contains(f.file(t), `"acme"`) {
		t.Error("acme is still there")
	}
	// A running provider stays listed until the restart takes it out.
	cc := all()["provider/cc"]
	if _, err := do(top.AIRequest{Action: top.EditRemove, Kind: prov, Name: "cc", Rev: cc.Rev}); err != nil {
		t.Fatal(err)
	}
	if e := all()["provider/cc"]; !e.Pending || e.Rev != "" {
		t.Errorf("cc: %+v", e)
	}
	refused("removing it twice", top.AIRequest{Action: top.EditRemove, Kind: prov, Name: "cc", Rev: cc.Rev})
	if s := f.logs.String(); strings.Contains(s, reloadSecret) || strings.Contains(s, "acme-secret") {
		t.Error("a secret is in the log")
	}
}

// What the gateway starts may look and not change; see also the live run in
// docs/top.md for a program from outside.
func TestControlSocketEdits(t *testing.T) {
	f, dir := topFileFixture(t)
	writeFile(t, filepath.Join(dir, "SOUL.md"), "soul")
	path := filepath.Join(controlDir(t), "conduit.pid"+ControlSocketSuffix)
	f.gw.SetControlSocket(path)
	f.gw.startControlSocket()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		f.gw.stopControlSocket(ctx)
	}()
	if a := controlAsk(t, path, `{"op":"top.file","file":{"action":"get","name":"SOUL.md"}}`); a.Status != http.StatusOK || !strings.Contains(string(a.Body), "soul") {
		t.Fatalf("get: %d %s", a.Status, a.Body)
	}
	if a := controlAsk(t, path, `{"op":"top.file","file":{"action":"save","name":"USER.md","text":"by the owner"}}`); a.Status != http.StatusOK {
		t.Errorf("save: %d %s", a.Status, a.Body)
	}
	if a := controlAsk(t, path, `{"op":"top.ai","ai":{"action":"list"}}`); a.Status != http.StatusOK || !strings.Contains(string(a.Body), "z-ai") {
		t.Errorf("ai list: %d %s", a.Status, a.Body)
	}
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3 to be a child process")
	}
	child := func(req string) string {
		out, err := exec.Command(py, "-c", `
import socket, sys
s = socket.socket(socket.AF_UNIX); s.connect(sys.argv[1]); s.sendall(sys.argv[2].encode() + b"\n")
print(s.makefile().readline())`, path, req).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return string(out)
	}
	if out := child(`{"op":"top.file","file":{"action":"get","name":"SOUL.md"}}`); !strings.Contains(out, "soul") {
		t.Errorf("a child may read: %s", out)
	}
	if !(runtime.GOOS == "linux") {
		t.Skip("this system does not say whose child a caller is")
	}
	for _, req := range []string{
		`{"op":"top.file","file":{"action":"save","name":"TOOLS.md","text":"by the agent"}}`,
		`{"op":"top.ai","ai":{"action":"save","kind":"alias","new":true,"values":{"name":"sneaky","model":"z-ai/x"}}}`,
		`{"op":"top.ai","ai":{"action":"remove","kind":"provider","name":"cc"}}`,
		`{"op":"top.skill","skill":{"action":"save","id":"/x","text":"by the agent"}}`,
		`{"op":"top.skill","skill":{"action":"create"}}`,
		`{"op":"top.skill","skill":{"action":"remove"}}`,
		`{"op":"top.skill","skill":{"action":"share"}}`,
		`{"op":"top.skill","skill":{"action":"unshare"}}`,
	} {
		if out := child(req); !strings.Contains(out, "not_allowed") {
			t.Errorf("%s: %s", req, out)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "TOOLS.md")); err == nil {
		t.Error("a child process wrote a core file")
	}
}

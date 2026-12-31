package gateway

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/config"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/skills"
	"conduit/internal/tools"
	"conduit/internal/tools/types"
	"conduit/internal/top"
)

type skillFixture struct {
	t    *testing.T
	gw   *Gateway
	root string // the skill directory
	data string // the members' directory's parent
}

func newSkillFixture(t *testing.T) *skillFixture {
	t.Helper()
	gw, _ := newTestGatewayWithSessions(t)
	f := &skillFixture{t: t, gw: gw, root: filepath.Join(t.TempDir(), "skills")}
	f.data = enableTestMembers(t, gw, "m_ana", "m_bo")
	if err := os.Mkdir(f.root, 0o755); err != nil {
		t.Fatal(err)
	}
	gw.skillsManager = skills.NewManager(skills.SkillsConfig{Enabled: true, SearchPaths: []string{f.root, filepath.Join(f.root, "..", "none")}})
	if err := gw.skillsManager.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	gw.memberStores = newMemberStores(&config.Config{}, gw.members, gw.sessions, gw.auditMember, newTestLogger())
	gw.memberStores.skills = gw.skillsFor
	t.Cleanup(gw.memberStores.Close)
	gw.tools = tools.NewRegistry(config.ToolsConfig{EnabledTools: []string{"Read"}})
	gw.tools.SetServices(&types.ToolServices{SkillsManager: gw.skillsManager, Members: gw.memberStores})
	return f
}

func (f *skillFixture) put(name, text string) string {
	f.t.Helper()
	dir := filepath.Join(f.root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		f.t.Fatal(err)
	}
	writeFile(f.t, filepath.Join(dir, "SKILL.md"), text)
	return dir
}

func (f *skillFixture) ask(r top.SkillRequest) (top.Skill, error) {
	f.t.Helper()
	s, err := f.gw.TopSkill(r, "test")
	if err != nil {
		return top.Skill{}, err
	}
	if len(s) != 1 {
		f.t.Fatalf("%s: %d skills", r.Action, len(s))
	}
	return s[0], nil
}

func (f *skillFixture) must(r top.SkillRequest) top.Skill {
	f.t.Helper()
	s, err := f.ask(r)
	if err != nil || s.Conflict {
		f.t.Fatalf("%s: %+v %v", r.Action, s, err)
	}
	return s
}

func (f *skillFixture) list() map[string]top.Skill {
	f.t.Helper()
	all, err := f.gw.TopSkill(top.SkillRequest{Action: top.EditList}, "test")
	if err != nil {
		f.t.Fatal(err)
	}
	out := map[string]top.Skill{}
	for _, s := range all {
		if s.Text != "" {
			f.t.Errorf("the list carries the text of %s", s.Name)
		}
		out[s.Name] = s
	}
	return out
}

// member runs the Skill tool as member id, admitted with what is shared now.
func (f *skillFixture) member(id, name string) string {
	f.t.Helper()
	p := mustMember(f.t, id)
	ctx := principal.With(context.Background(), p)
	m, err := f.gw.members.Lookup(id)
	if err != nil {
		f.t.Fatal(err)
	}
	ctx = principal.WithSkills(ctx, f.gw.memberSkillList(m))
	res, err := f.gw.tools.ExecuteTool(ctx, "Skill", map[string]interface{}{"name": name})
	if err != nil {
		return "refused: " + err.Error()
	}
	if !res.Success {
		return "refused: " + res.Error
	}
	return res.Content
}

const bakingSkill = "---\nname: baking\ndescription: Plan a bake\n---\n\n# Baking\n\nCount backwards.\n"

func TestTopSkillCRUD(t *testing.T) {
	f := newSkillFixture(t)
	f.put("scan", "---\nname: scan\ndescription: Scan\nrequires:\n  anyBins: [\"no-such-binary-acme\"]\n---\n\nScan.\n")
	f.put("broken", "no header here\n")

	// The form offers the directories of the config.
	n := f.must(top.SkillRequest{Action: top.EditNew})
	if len(n.Fields) != 3 || n.Fields[2].Value != f.root {
		t.Fatalf("form: %+v", n.Fields)
	}
	for _, bad := range []map[string]string{
		{"name": "../up", "description": "x", "root": f.root},
		{"name": "", "description": "x", "root": f.root},
		{"name": "ok", "description": " \n", "root": f.root},
		{"name": "ok", "description": "x", "root": t.TempDir()},
	} {
		if _, err := f.ask(top.SkillRequest{Action: top.SkillCreate, Values: bad}); err == nil {
			t.Errorf("created %v", bad)
		}
	}
	s := f.must(top.SkillRequest{Action: top.SkillCreate, Values: map[string]string{"name": "baking", "description": "Plan: a \"bake\"\n# now", "root": f.root}})
	if s.Problem != "" || s.Description != `Plan: a "bake" # now` || s.ID != filepath.Join(f.root, "baking") {
		t.Fatalf("created: %+v", s)
	}
	if !hasTool(f.gw, "skill_baking") {
		t.Error("the agent does not have the new skill")
	}
	if _, err := f.ask(top.SkillRequest{Action: top.SkillCreate, Values: map[string]string{"name": "baking", "description": "x", "root": f.root}}); err == nil {
		t.Error("made over one that is there")
	}

	// What does not work is listed with its reason.
	l := f.list()
	if len(l) != 3 || !strings.Contains(l["scan"].Problem, "no-such-binary-acme") || l["broken"].Problem == "" {
		t.Fatalf("list: %+v", l)
	}

	got := f.must(top.SkillRequest{Action: top.EditGet, ID: s.ID})
	for _, bad := range []string{"no header", "---\nname: bad name!\ndescription: x\n---\nx", "---\nname: scan\ndescription: x\n---\nx", bakingSkill + "\x00"} {
		if _, err := f.ask(top.SkillRequest{Action: top.EditSave, ID: s.ID, Rev: got.Rev, Text: bad}); err == nil {
			t.Errorf("saved %q", bad)
		}
	}
	saved := f.must(top.SkillRequest{Action: top.EditSave, ID: s.ID, Rev: got.Rev, Text: bakingSkill})
	if b, _ := os.ReadFile(filepath.Join(s.ID, "SKILL.md.bak")); string(b) != got.Text {
		t.Errorf("the version before: %q", b)
	}
	// The broken one is repaired here too.
	b := f.must(top.SkillRequest{Action: top.EditGet, ID: l["broken"].ID})
	if x := f.must(top.SkillRequest{Action: top.EditSave, ID: b.ID, Rev: b.Rev, Text: "---\nname: broken\ndescription: fixed\n---\nfine\n"}); x.Problem != "" {
		t.Errorf("repaired: %+v", x)
	}

	// The agent wrote in between.
	writeFile(t, filepath.Join(s.ID, "SKILL.md"), bakingSkill+"more\n")
	for _, a := range []string{top.EditSave, top.EditRemove, top.SkillShare} {
		if c, err := f.ask(top.SkillRequest{Action: a, ID: s.ID, Rev: saved.Rev, Text: bakingSkill}); err != nil || !c.Conflict {
			t.Errorf("%s over a newer text: %+v %v", a, c, err)
		}
	}

	// Only a directory of the list is a skill.
	other := t.TempDir()
	writeFile(t, filepath.Join(other, "SKILL.md"), bakingSkill)
	for _, id := range []string{other, "", f.root, f.root + "/baking/../scan"} {
		if x, err := f.ask(top.SkillRequest{Action: top.EditGet, ID: id}); err == nil {
			t.Errorf("read %q: %+v", id, x)
		}
	}

	// Removal keeps the directory where nothing finds it.
	writeFile(t, filepath.Join(s.ID, "helper.txt"), "kept")
	r := f.must(top.SkillRequest{Action: top.EditRemove, ID: s.ID, Rev: f.list()["baking"].Rev})
	if _, there := f.list()["baking"]; there || hasTool(f.gw, "skill_baking") {
		t.Error("still there")
	}
	kept, _ := filepath.Glob(filepath.Join(f.root, ".removed", "baking-*", "helper.txt"))
	if len(kept) != 1 || !strings.Contains(r.Note, filepath.Dir(kept[0])) {
		t.Errorf("kept: %v, note %q", kept, r.Note)
	}
}

func hasTool(g *Gateway, name string) bool {
	return g.tools.SkillToolConflict([]string{name}) == "" && g.tools.IsToolEnabled(name)
}

func TestTopSkillLinkIsNotFollowed(t *testing.T) {
	f := newSkillFixture(t)
	secret := filepath.Join(t.TempDir(), "secret")
	writeFile(t, secret, bakingSkill)
	dir := filepath.Join(f.root, "linked")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(dir, "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{top.EditGet, top.EditSave, top.SkillShare} {
		if s, err := f.ask(top.SkillRequest{Action: a, ID: dir, Text: bakingSkill}); err == nil {
			t.Errorf("%s through a link: %+v", a, s)
		}
	}
	// It can be moved away: a rename follows nothing.
	f.must(top.SkillRequest{Action: top.EditRemove, ID: dir})
	if _, err := os.Stat(secret); err != nil {
		t.Error("the link's target went too")
	}
}

func TestTopSkillSharing(t *testing.T) {
	f := newSkillFixture(t)
	dir := f.put("baking", bakingSkill)
	f.put("empty", "---\nname: empty\ndescription: Nothing yet\n---\n")
	if got := f.member("m_ana", "baking"); !strings.HasPrefix(got, "refused") {
		t.Fatalf("before sharing: %q", got)
	}
	if _, err := f.ask(top.SkillRequest{Action: top.SkillShare, ID: filepath.Join(f.root, "empty"), Rev: f.list()["empty"].Rev}); err == nil {
		t.Error("shared a skill without instructions")
	}
	s := f.must(top.SkillRequest{Action: top.SkillShare, ID: dir, Rev: f.list()["baking"].Rev})
	if s.Shared == nil || s.Older {
		t.Fatalf("shared: %+v", s)
	}
	for _, id := range []string{"m_ana", "m_bo"} {
		if got := f.member(id, "Baking"); !strings.Contains(got, "Count backwards.") || strings.Contains(got, "description:") {
			t.Errorf("%s reads %q", id, got)
		}
	}
	if got := f.member("m_ana", "empty"); !strings.HasPrefix(got, "refused") || strings.Contains(got, f.root) {
		t.Errorf("not shared: %q", got)
	}
	// It is the members' tool only, and bound to what was admitted.
	own := principal.With(context.Background(), principal.Owner)
	if res, _ := f.gw.tools.ExecuteTool(own, "Skill", map[string]interface{}{"name": "baking"}); res != nil && res.Success {
		t.Error("the owner has the member tool")
	}
	// A guest has none.
	if g := f.gw.memberSkillList(members.Member{ID: "m_guest", Kind: members.KindGuest}); g != nil {
		t.Errorf("a guest: %v", g)
	}
	// A new store reads the same file: it outlives a restart.
	if k, err := members.NewStore(f.data).SharedSkills(); err != nil || len(k) != 1 || k[0].Name != "baking" {
		t.Errorf("after a restart: %v %v", k, err)
	}
	if st, err := os.Stat(filepath.Join(f.gw.members.Root(), members.SharedSkillsFile)); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("file mode: %v %v", st, err)
	}

	// The owner's own change reaches members; the agent's waits.
	s = f.must(top.SkillRequest{Action: top.EditSave, ID: dir, Rev: s.Rev, Text: strings.Replace(bakingSkill, "backwards", "forwards", 1)})
	if s.Older || !strings.Contains(f.member("m_ana", "baking"), "forwards") {
		t.Errorf("after the owner's save: %+v", s)
	}
	writeFile(t, filepath.Join(dir, "SKILL.md"), bakingSkill+"INJECTED\n")
	if s = f.list()["baking"]; !s.Older || strings.Contains(f.member("m_ana", "baking"), "INJECTED") {
		t.Fatalf("the agent's text reached a member: %+v", s)
	}
	// Nor with a save on top of it.
	s = f.must(top.SkillRequest{Action: top.EditSave, ID: dir, Rev: s.Rev, Text: bakingSkill + "INJECTED\nand mine\n"})
	if !s.Older || strings.Contains(f.member("m_ana", "baking"), "INJECTED") {
		t.Fatalf("a save shared it: %+v", s)
	}
	s = f.must(top.SkillRequest{Action: top.SkillShare, ID: dir, Rev: s.Rev})
	if s.Older || !strings.Contains(f.member("m_ana", "baking"), "and mine") {
		t.Errorf("shared again: %+v", s)
	}

	// Gone from the disk: the copy stays until it is ended.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if s = f.list()["baking"]; !s.Gone || s.Shared == nil {
		t.Fatalf("gone: %+v", s)
	}
	if s = f.must(top.SkillRequest{Action: top.SkillUnshare, ID: dir}); s.Shared != nil {
		t.Errorf("unshared: %+v", s)
	}
	if got := f.member("m_ana", "baking"); !strings.HasPrefix(got, "refused") {
		t.Errorf("after unsharing: %q", got)
	}

	// Removing a shared skill ends the sharing.
	dir = f.put("baking", bakingSkill)
	s = f.must(top.SkillRequest{Action: top.SkillShare, ID: dir, Rev: f.list()["baking"].Rev})
	f.must(top.SkillRequest{Action: top.EditRemove, ID: dir, Rev: s.Rev})
	if k, _ := f.gw.members.SharedSkills(); len(k) != 0 {
		t.Errorf("still shared: %v", k)
	}
}

func TestTopSkillsOff(t *testing.T) {
	f := newSkillFixture(t)
	f.gw.skillsManager = nil
	if _, err := f.gw.TopSkill(top.SkillRequest{Action: top.EditList}, "test"); err == nil {
		t.Error("a list while skills are off")
	}
}

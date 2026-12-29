package gateway

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"conduit/internal/ai"
	"conduit/internal/approval"
	"conduit/internal/config"
	"conduit/internal/members"
	"conduit/internal/plugins"
	"conduit/internal/policy"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/tools"
	"conduit/internal/tools/types"
)

// "log" keeps one file of lines in its private directory (or in $LOG_DIR
// for the owner's instance) and says what it was given; every start is
// noted in $STARTS when that is set. It reads sky and diary as peers.
const logPlugin = `#!/bin/sh
D="${CONDUIT_PLUGIN_DATA:-/nonexistent}"
echo "$2 $3" >> "$D/runs"
case "$2" in
manifest) cat <<'JSON'
{"protocol":1,"name":"log","version":"0.1","description":"Keeps a log.","guide":"Write what the owner says.",
 "tools":[{"name":"add","description":"Add a line.","input_schema":{"type":"object"},"effect":"write"},
          {"name":"show","description":"Show all.","input_schema":{"type":"object"},"effect":"read","share":true},
          {"name":"join","description":"Join.","input_schema":{"type":"object"},"effect":"read",
           "needs":[{"as":"diary","plugin":"diary","tool":"show"},{"as":"sky","plugin":"sky","tool":"now"},{"as":"secret","plugin":"sky","tool":"home"}]},
          {"name":"wipe","description":"Wipe.","input_schema":{"type":"object"},"effect":"write","origins":["tap","cli"]},
          {"name":"env","description":"Environment.","input_schema":{"type":"object"},"effect":"read"},
          {"name":"slow","description":"Slow.","input_schema":{"type":"object"},"effect":"read"},
          {"name":"crash","description":"Crash.","input_schema":{"type":"object"},"effect":"read"},
          {"name":"tick","description":"Tick.","input_schema":{"type":"object"},"effect":"write","origins":["timer"]},
          {"name":"paths","description":"Where files are.","input_schema":{"type":"object"},"effect":"read"}]}
JSON
;;
call)
  req=$(cat)
  case "$3" in
  add) printf '%s\n' "$req" | sed 's/.*"line":"\([^"]*\)".*/\1/' >> "$D/log"; echo '{"ok":true,"content":"added"}';;
  show) c=$(cat "$D/log" 2>/dev/null | tr '\n' ' '); printf '{"ok":true,"content":"log: %s","data":{"log":"%s","at":"%s"}}\n' "$c" "$c" "$D";;
  join) printf '%s' "$req" > "$D/join"; echo '{"ok":true,"content":"joined"}';;
  wipe) : > "$D/log"; echo '{"ok":true,"content":"wiped"}';;
  tick) echo t >> "$D/ticks"; echo '{"ok":true,"content":""}';;
  env) env > "$D/env"; printf '{"ok":false,"error":"kept in %s"}\n' "$D";;
  slow) touch "$D/slow"; sleep 30; touch "$D/slept"; echo '{"ok":true,"content":"late"}';;
  crash) echo "stderr says $D $req" >&2; exit 3;;
  *) echo '{"ok":true,"content":"x"}';;
  esac;;
*) exit 2;;
esac
`

const skyPlugin = `#!/bin/sh
case "$2" in
manifest) cat <<'JSON'
{"protocol":1,"name":"sky","version":"0.1","description":"Weather.","guide":"",
 "tools":[{"name":"now","description":"Now.","input_schema":{"type":"object"},"effect":"read","share":true},
          {"name":"home","description":"The owner's home.","input_schema":{"type":"object"},"effect":"read","share":true}]}
JSON
;;
call) req=$(cat); who=$(printf '%s' "$req" | sed 's/.*"principal":"\([^"]*\)".*/\1/'); printf '{"ok":true,"content":"%s for %s"}\n' "$3" "$who";;
*) exit 2;;
esac
`

type memberPluginHarness struct {
	t    *testing.T
	gw   *Gateway
	root string
	reg  *tools.Registry
	prov *principalProvider
}

func newMemberPluginHarness(t *testing.T, change ...func([]config.PluginEntry)) *memberPluginHarness {
	t.Helper()
	gw, _, prov := newPrincipalGateway(t)
	root := enableTestMembers(t, gw, "m_alice", "m_bob")
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	t.Setenv("OWNER_SECRET", "hunter2")
	entries := []config.PluginEntry{
		{Name: "log", Path: write("log", logPlugin), Env: map[string]string{"OWNER_KEY": "owner-key"}, PrivateData: true,
			Members: "own", MemberConsent: true, MemberEnv: map[string]string{"MODE": "member"}, TrustedOutput: true,
			Reads: []string{"diary.show", "sky.now", "sky.home"}, TimeoutSeconds: 20},
		{Name: "diary", Path: write("diary", strings.NewReplacer(`"name":"log"`, `"name":"diary"`, `"plugin":"diary"`, `"plugin":"log"`).Replace(logPlugin)), PrivateData: true, Members: "own"},
		{Name: "sky", Path: write("sky", skyPlugin), Members: "shared", MemberTools: []string{"now"}},
		{Name: "priv", Path: write("priv", strings.ReplaceAll(skyPlugin, `"name":"sky"`, `"name":"priv"`))},
	}
	for _, c := range change {
		c(entries)
	}
	cfg := config.PluginsConfig{Entries: entries}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	h := &memberPluginHarness{t: t, gw: gw, root: root, prov: prov}
	gw.plugins = plugins.Load(context.Background(), cfg, root, newTestLogger())
	h.reg = tools.NewRegistry(config.ToolsConfig{Sandbox: config.SandboxConfig{WorkspaceDir: dir}})
	var ts []types.Tool
	for _, p := range gw.plugins {
		if !p.Loaded() {
			t.Fatalf("%s: %v", p.Name(), p.Err)
		}
		ts = append(ts, p.Tools()...)
	}
	h.reg.SetPluginTools(ts)
	gw.initApprovals()
	t.Cleanup(gw.approvals.Close)
	h.reg.SetServices(&types.ToolServices{Approvals: gw.approvals})
	gw.tools = h.reg
	gw.memberPlugins = newMemberPlugins(gw)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		gw.memberPlugins.close(ctx)
	})
	h.reg.SetMemberPluginTools(gw.memberPlugins)
	return h
}

func (h *memberPluginHarness) switchOn(id string, names ...string) {
	h.t.Helper()
	wireEdit(h.t, h.root, func(f *members.File) {
		if err := f.SetPlugins(id, names); err != nil {
			h.t.Fatal(err)
		}
	})
}

func (h *memberPluginHarness) as(id string) (context.Context, principal.Principal) {
	h.t.Helper()
	p := principal.Owner
	if id != "owner" {
		var err error
		if p, err = principal.Member(id); err != nil {
			h.t.Fatal(err)
		}
	}
	return principal.With(context.Background(), p), p
}

func (h *memberPluginHarness) call(id, tool string, args map[string]any) *types.ToolResult {
	h.t.Helper()
	ctx, _ := h.as(id)
	if args == nil {
		args = map[string]any{}
	}
	res, err := h.reg.ExecuteTool(ctx, tool, args)
	if err != nil {
		h.t.Fatalf("%s as %s: %v", tool, id, err)
	}
	return res
}

func (h *memberPluginHarness) command(id, text string) string {
	h.t.Helper()
	ctx, p := h.as(id)
	return h.gw.memberPluginsCommand(ctx, p, text, "test")
}

var noticeCode = regexp.MustCompile(`/plugins (?:accept|delete) \w+ (\d{6})`)

func (h *memberPluginHarness) accept(id, name string) {
	h.t.Helper()
	m := noticeCode.FindStringSubmatch(h.command(id, "/plugins accept "+name))
	if m == nil {
		h.t.Fatal("no code in the notice")
	}
	if got := h.command(id, "/plugins accept "+name+" "+m[1]); !strings.Contains(got, "is on for you") {
		h.t.Fatalf("accept: %s", got)
	}
}

func (h *memberPluginHarness) dir(id, plugin string) string {
	return filepath.Join(h.root, "members", id, "plugin-data", plugin)
}

func (h *memberPluginHarness) toolNames(id string) string {
	ctx, p := h.as(id)
	var out []string
	for _, t := range h.gw.memberPlugins.forTurn(ctx, p).Tools {
		out = append(out, t.Name)
	}
	return strings.Join(out, " ")
}

func refused(r *types.ToolResult) bool {
	return !r.Success && strings.Contains(r.Error, "not available in this conversation")
}

// Two members and the owner have the same plugin, each their own data.
func TestMemberPlugins_EachTheirOwn(t *testing.T) {
	h := newMemberPluginHarness(t)
	h.switchOn("m_alice", "log", "diary", "sky")
	h.switchOn("m_bob", "log")
	h.accept("m_alice", "log")
	h.accept("m_bob", "log")

	for id, line := range map[string]string{"owner": "owner-line", "m_alice": "alice-line", "m_bob": "bob-line"} {
		if r := h.call(id, "log_add", map[string]any{"line": line}); !r.Success {
			t.Fatalf("%s add: %+v", id, r)
		}
	}
	if r := h.call("m_alice", "diary_add", map[string]any{"line": "alice-diary"}); !r.Success {
		t.Fatalf("%+v", r)
	}
	h.call("owner", "diary_add", map[string]any{"line": "owner-diary"})
	for id, line := range map[string]string{"owner": "owner-line", "m_alice": "alice-line", "m_bob": "bob-line"} {
		r := h.call(id, "log_show", nil)
		if strings.TrimSpace(r.Content) != "log: "+line {
			t.Errorf("%s sees %q", id, r.Content)
		}
		if r.Untrusted != (id != "owner") {
			t.Errorf("%s: untrusted = %v", id, r.Untrusted)
		}
	}

	// Peers: alice's own diary and the shared tool, never the owner's, and
	// not a tool of the shared plugin members may not call.
	h.call("m_alice", "log_join", nil)
	raw, err := os.ReadFile(filepath.Join(h.dir("m_alice", "log"), "join"))
	if err != nil {
		t.Fatal(err)
	}
	if s := string(raw); strings.Contains(s, "owner-diary") || strings.Contains(s, "home for") || !strings.Contains(s, `"secret":{"ok":false`) {
		t.Errorf("peers: %s", s)
	}
	h.call("m_bob", "log_join", nil)
	raw, _ = os.ReadFile(filepath.Join(h.dir("m_bob", "log"), "join"))
	if s := string(raw); strings.Contains(s, "diary\":{\"ok\":true") || strings.Contains(s, "sky\":{\"ok\":true") {
		t.Errorf("bob has neither diary nor sky: %s", s)
	}

	// Shared: the owner's instance, told who asks.
	if r := h.call("m_alice", "sky_now", nil); r.Content != "now for m_alice" || !r.Untrusted {
		t.Errorf("%+v", r)
	}
	for _, name := range []string{"sky_home", "priv_now", "log_paths", "log_tick"} {
		if r := h.call("m_alice", name, nil); !refused(r) {
			t.Errorf("%s: %+v", name, r)
		}
	}
	for _, name := range []string{"sky_now", "diary_show"} {
		if r := h.call("m_bob", name, nil); !refused(r) {
			t.Errorf("bob %s: %+v", name, r)
		}
	}
	if got := h.toolNames("m_bob"); got != "log_add log_crash log_env log_join log_show log_slow log_wipe" {
		t.Errorf("bob's tools: %s", got)
	}

	// Modes, and nothing of a member's under the owner's directory.
	for _, d := range []string{h.dir("m_alice", "log"), filepath.Dir(h.dir("m_alice", "log")), filepath.Join(h.root, "members", "m_alice")} {
		if fi, err := os.Stat(d); err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v %v", d, fi, err)
		}
	}
}

// What a member's instance is given, and what of a failure they see.
func TestMemberPlugins_EnvironmentAndErrors(t *testing.T) {
	h := newMemberPluginHarness(t)
	h.switchOn("m_alice", "log")
	h.accept("m_alice", "log")
	r := h.call("m_alice", "log_env", nil)
	if strings.Contains(r.Error, h.root) || !strings.Contains(r.Error, "kept in …") {
		t.Errorf("path in the answer: %q", r.Error)
	}
	raw, _ := os.ReadFile(filepath.Join(h.dir("m_alice", "log"), "env"))
	env := string(raw)
	home, _ := os.UserHomeDir()
	for _, bad := range []string{"owner-key", "hunter2", "USER=", "LOGNAME=", "HOME=" + home + "\n"} {
		if strings.Contains(env, bad) {
			t.Errorf("environment has %q:\n%s", bad, env)
		}
	}
	for _, want := range []string{"MODE=member", "CONDUIT_PLUGIN_MEMBER=m_alice", "HOME=" + h.dir("m_alice", "log"), "TMPDIR="} {
		if !strings.Contains(env, want) {
			t.Errorf("environment lacks %q:\n%s", want, env)
		}
	}
	r = h.call("m_alice", "log_crash", map[string]any{"x": "words"})
	if r.Error != "The log plugin could not answer." || r.Content != "" {
		t.Errorf("crash: %+v", r)
	}
	h.call("owner", "log_env", nil)
	raw, _ = os.ReadFile(filepath.Join(h.root, "plugin-data", "log", "env"))
	if s := string(raw); !strings.Contains(s, "OWNER_KEY=owner-key") || strings.Contains(s, "MEMBER") || strings.Contains(s, "MODE=") {
		t.Errorf("owner's environment: %s", s)
	}
}

// Nothing starts without the switch, nor without the member's own yes.
func TestMemberPlugins_SwitchAndConsent(t *testing.T) {
	h := newMemberPluginHarness(t)
	if got := h.toolNames("m_alice"); got != "" {
		t.Fatalf("without the switch: %s", got)
	}
	if got := h.command("m_alice", "/plugins"); !strings.HasPrefix(got, "You have no plugins") {
		t.Error(got)
	}
	if got := h.command("m_alice", "/plugins accept log"); !strings.Contains(got, "You have no plugin called") {
		t.Error(got)
	}
	h.switchOn("m_alice", "log")
	ctx, p := h.as("m_alice")
	mp := h.gw.memberPlugins.forTurn(ctx, p)
	if len(mp.Tools) != 0 || mp.Guide != "" || strings.Join(mp.Waiting, ",") != "log" {
		t.Fatalf("before the yes: %+v", mp)
	}
	if r := h.call("m_alice", "log_show", nil); !refused(r) {
		t.Errorf("%+v", r)
	}
	if _, err := os.Stat(h.dir("m_alice", "log")); !os.IsNotExist(err) {
		t.Fatal("the plugin started before the yes")
	}

	notice := h.command("m_alice", "/plugins accept log")
	for _, want := range []string{"Conduit server", "could technically open", "withdraw"} {
		if !strings.Contains(notice, want) {
			t.Errorf("notice lacks %q", want)
		}
	}
	code := noticeCode.FindStringSubmatch(notice)[1]
	// Not for someone else, not by the owner, not with another code, and
	// the owner's switch does not answer.
	h.switchOn("m_bob", "log")
	if got := h.command("m_bob", "/plugins accept log "+code); !strings.Contains(got, "wrong or has expired") {
		t.Error(got)
	}
	if got := h.command("owner", "/plugins accept log "+code); got != memberCommandRefusal {
		t.Error(got)
	}
	bad := "000000"
	if code == bad {
		bad = "000001"
	}
	if got := h.command("m_alice", "/plugins accept log "+bad); !strings.Contains(got, "wrong or has expired") {
		t.Error(got)
	}
	if got := h.command("m_alice", "/plugins accept log "+code); !strings.Contains(got, "is on for you") {
		t.Fatal(got)
	}
	c, err := h.gw.members.PluginConsents("m_alice")
	if err != nil || !c["log"].Accepts(pluginNoticeVersion) || c["log"].Client != "test" {
		t.Fatalf("record: %+v %v", c, err)
	}
	if !hasEvent(auditEvents(t, h.root, "m_alice"), members.EventPluginConsent) {
		t.Error("no audit line")
	}
	if !strings.Contains(h.toolNames("m_alice"), "log_show") {
		t.Error("not on after the yes")
	}
	// A later notice asks again.
	if c["log"].Accepts(pluginNoticeVersion + 1) {
		t.Error("an old yes counts for a new notice")
	}
	// An unreadable record is no yes.
	path := filepath.Join(h.root, "members", "m_alice", members.PluginConsentFile)
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := h.call("m_alice", "log_show", nil); !refused(r) {
		t.Errorf("%+v", r)
	}
}

// Codes expire and stop working after wrong guesses.
func TestMemberPlugins_Codes(t *testing.T) {
	h := newMemberPluginHarness(t)
	mp := h.gw.memberPlugins
	now := time.Now()
	mp.now = func() time.Time { return now }
	code, _ := mp.newCode("m_alice", "accept", "log")
	if mp.takeCode("m_alice", "delete", "log", code) || mp.takeCode("m_alice", "accept", "diary", code) {
		t.Fatal("a code is for one action on one plugin")
	}
	now = now.Add(memberPluginCodeTTL)
	if mp.takeCode("m_alice", "accept", "log", code) {
		t.Fatal("expired code taken")
	}
	code, _ = mp.newCode("m_alice", "accept", "log")
	for i := 0; i < memberPluginCodeTries; i++ {
		mp.takeCode("m_alice", "accept", "log", "x")
	}
	if mp.takeCode("m_alice", "accept", "log", code) {
		t.Fatal("code survived the guesses")
	}
	code, _ = mp.newCode("m_alice", "accept", "log")
	if !mp.takeCode("m_alice", "accept", "log", code) || mp.takeCode("m_alice", "accept", "log", code) {
		t.Fatal("a code works once")
	}
}

// Taking it back stops a running call and offers deletion; deleting
// leaves nothing; disabling and switching off stop it too.
func TestMemberPlugins_StopAndDelete(t *testing.T) {
	stops := map[string]func(h *memberPluginHarness){
		"withdraw": func(h *memberPluginHarness) {
			if got := h.command("m_alice", "/plugins withdraw log"); !strings.Contains(got, "/plugins delete log") {
				h.t.Error(got)
			}
		},
		"disabled":   func(h *memberPluginHarness) { setMemberDisabled(h.t, h.root, "m_alice"); h.gw.memberPlugins.sweep() },
		"switch off": func(h *memberPluginHarness) { h.switchOn("m_alice"); h.gw.memberPlugins.sweep() },
	}
	for name, stop := range stops {
		t.Run(name, func(t *testing.T) {
			h := newMemberPluginHarness(t)
			h.switchOn("m_alice", "log")
			h.accept("m_alice", "log")
			h.call("m_alice", "log_add", map[string]any{"line": "kept"})
			done := make(chan *types.ToolResult, 1)
			go func() { done <- h.call("m_alice", "log_slow", nil) }()
			waitFor(t, 10*time.Second, "the plugin", func() bool { _, err := os.Stat(filepath.Join(h.dir("m_alice", "log"), "slow")); return err == nil })
			stop(h)
			select {
			case r := <-done:
				if r.Success || r.Error != "The log plugin was stopped." {
					t.Errorf("%+v", r)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the call went on")
			}
			if r := h.call("m_alice", "log_show", nil); !refused(r) {
				t.Errorf("%+v", r)
			}
			if _, err := os.Stat(filepath.Join(h.dir("m_alice", "log"), "log")); err != nil {
				t.Error("stopping deleted the records")
			}
			if name != "withdraw" {
				return
			}
			m := noticeCode.FindStringSubmatch(h.command("m_alice", "/plugins delete log"))
			if m == nil {
				t.Fatal("no code")
			}
			if got := h.command("m_alice", "/plugins delete log "+m[1]); !strings.Contains(got, "are deleted") {
				t.Fatal(got)
			}
			if _, err := os.Stat(h.dir("m_alice", "log")); !os.IsNotExist(err) {
				t.Error("records left")
			}
		})
	}
}

// A name the owner's registry refused is refused to members too, and a
// guest has nothing whatever the registry file says.
func TestMemberPlugins_NamesAndGuests(t *testing.T) {
	h := newMemberPluginHarness(t)
	h.switchOn("m_alice", "diary")
	h.reg.SetPluginTools(nil)
	if got := h.toolNames("m_alice"); got != "" {
		t.Errorf("unregistered tools offered: %s", got)
	}
	if r := h.call("m_alice", "diary_show", nil); r.Success {
		t.Errorf("%+v", r)
	}
	wireEdit(t, h.root, func(f *members.File) {
		if _, err := f.Add("m_gus", "Gus", members.KindGuest, time.Now(), ptrTime(time.Now().Add(time.Hour))); err != nil {
			t.Fatal(err)
		}
		if err := f.SetPlugins("m_gus", []string{"sky"}); err == nil {
			t.Error("a guest was given a plugin")
		}
		for i := range f.Members {
			if f.Members[i].ID == "m_gus" {
				f.Members[i].Limits.Plugins = []string{"sky"}
			}
		}
	})
	a, err := h.gw.memberPlugins.allowed("m_gus", h.gw.plugins)
	if err != nil || len(a.own)+len(a.shared) != 0 {
		t.Errorf("guest: %+v %v", a, err)
	}
}

func ptrTime(t time.Time) *time.Time { return &t }

// The timer calls each allowed instance that has a directory.
func TestMemberPlugins_Timer(t *testing.T) {
	h := newMemberPluginHarness(t, func(es []config.PluginEntry) {
		for i := range es {
			if es[i].PrivateData {
				es[i].Tick = &config.PluginTick{Tool: "tick", EverySeconds: 30}
			}
		}
	})
	mp := h.gw.memberPlugins
	mp.every, mp.tickEvery = 50*time.Millisecond, 10*time.Millisecond
	h.switchOn("m_alice", "log", "diary")
	h.switchOn("m_bob", "diary") // never used it: no directory
	h.toolNames("m_alice")       // diary starts; log waits for a yes
	mp.startTimers(context.Background())
	waitFor(t, 10*time.Second, "the plugin", func() bool {
		b, _ := os.ReadFile(filepath.Join(h.dir("m_alice", "diary"), "ticks"))
		return strings.Count(string(b), "t") >= 2
	})
	for _, d := range []string{h.dir("m_alice", "log"), h.dir("m_bob", "diary")} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Errorf("%s was started by the timer", d)
		}
	}
	h.switchOn("m_alice")
	time.Sleep(200 * time.Millisecond)
	before, _ := os.ReadFile(filepath.Join(h.dir("m_alice", "diary"), "ticks"))
	time.Sleep(200 * time.Millisecond)
	after, _ := os.ReadFile(filepath.Join(h.dir("m_alice", "diary"), "ticks"))
	if len(before) != len(after) {
		t.Error("the timer went on after the switch was off")
	}
}

// A tool that is the person's own to use asks that member, in their chat,
// and only they can agree; it then runs on their instance.
func TestMemberPlugins_ApprovalIsTheMembers(t *testing.T) {
	h := newMemberPluginHarness(t)
	h.switchOn("m_alice", "diary")
	h.call("m_alice", "diary_add", map[string]any{"line": "alice-diary"})
	h.call("owner", "diary_add", map[string]any{"line": "owner-diary"})
	ctx, _ := h.as("m_alice")
	r, err := h.reg.ExecuteTool(ctx, "diary_wipe", map[string]any{})
	if err != nil || r.Success {
		t.Fatalf("a turn nobody is in: %+v %v", r, err)
	}
	if got := strings.TrimSpace(h.call("m_alice", "diary_show", nil).Content); got != "log: alice-diary" {
		t.Errorf("ran without approval: %s", got)
	}
	var tool types.Tool
	_, p := h.as("m_alice")
	tool, _ = h.gw.memberPlugins.MemberPluginTool(ctx, p, "diary_wipe")
	if d := tool.Description(); strings.Contains(d, "owner") || !strings.Contains(d, "approve") {
		t.Errorf("description: %s", d)
	}
}

// liveAs is a turn id is in, on their own chat, collecting its notices.
func (h *memberPluginHarness) liveAs(id string) (context.Context, func() []string) {
	ctx, _ := h.as(id)
	var mu sync.Mutex
	var notices []string
	return approval.WithInteractiveOrigin(ctx, approval.Origin{Source: "telegram", ChannelID: "telegram", UserID: "u-" + id, SessionKey: "s-" + id,
			Notify: func(_ context.Context, n approval.Notice) error {
				mu.Lock()
				defer mu.Unlock()
				notices = append(notices, n.Text)
				return nil
			}}), func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), notices...)
		}
}

// The approval is bound to the member and their arguments: the owner and
// another member cannot give it, and what runs later is checked again.
func TestMemberPlugins_ApprovedRun(t *testing.T) {
	h := newMemberPluginHarness(t)
	h.reg.SetPolicyEngine(policy.New(policy.Config{Mode: policy.ModeShadow, Default: policy.Allow,
		Classes: map[string]policy.Decision{"plugin.diary.add": policy.Ask, "plugin.sky": policy.Deny, "plugin.log.add": policy.Deny}}, nil))
	h.switchOn("m_alice", "diary", "log", "sky")
	h.switchOn("m_bob", "diary")
	h.accept("m_alice", "log")
	h.call("owner", "diary_add", map[string]any{"line": "owner-diary"})
	show := func() string { return strings.TrimSpace(h.call("m_alice", "diary_show", nil).Content) }
	ask := func(tool string, args map[string]any) (code string, notices func() []string) {
		t.Helper()
		ctx, notices := h.liveAs("m_alice")
		r, err := h.reg.ExecuteTool(ctx, tool, args)
		if err != nil || r.Data["approval_status"] != "pending" {
			t.Fatalf("%s: %+v %v", tool, r, err)
		}
		if strings.Contains(r.Content, "owner") || !strings.Contains(r.Content, "the user's approval") {
			t.Errorf("pending text: %s", r.Content)
		}
		p := h.gw.approvals.Pending("s-m_alice")
		if len(p) != 1 || p[0].Principal != "m_alice" {
			t.Fatalf("pending: %+v", p)
		}
		if n := notices(); len(n) == 0 || strings.Contains(n[0], "owner's tool") {
			t.Errorf("prompt: %v", n)
		}
		return p[0].Code, notices
	}
	reply := func(id, code string) {
		_, p := h.as(id)
		h.gw.approvals.HandleReply(context.Background(), approval.Inbound{ChannelID: "telegram", UserID: "u-m_alice", SessionKey: "s-m_alice", Text: "yes " + code, Principal: p})
		h.gw.approvals.Wait()
	}

	// The policy says ask: it waits for alice.
	code, _ := ask("diary_add", map[string]any{"line": "alice-diary"})
	reply("owner", code)
	reply("m_bob", code)
	if got := show(); got != "log:" {
		t.Fatalf("ran on another's yes: %q", got)
	}
	reply("m_alice", code)
	if got := show(); got != "log: alice-diary" {
		t.Fatalf("after alice's yes: %q", got)
	}
	// Her own to use: the same, and only her copy is wiped.
	code, _ = ask("diary_wipe", map[string]any{})
	reply("m_alice", code)
	if got := show(); got != "log:" {
		t.Errorf("not wiped: %q", got)
	}
	if got := h.call("owner", "diary_show", nil).Content; !strings.Contains(got, "owner-diary") {
		t.Errorf("the owner's: %q", got)
	}
	// Switched off between the question and the yes.
	code, _ = ask("diary_add", map[string]any{"line": "too-late"})
	h.switchOn("m_alice", "log", "sky")
	reply("m_alice", code)
	raw, _ := os.ReadFile(filepath.Join(h.dir("m_alice", "diary"), "log"))
	if strings.Contains(string(raw), "too-late") {
		t.Error("ran after the switch was off")
	}
	// deny holds for a member's write; a read has no policy.
	if r := h.call("m_alice", "log_add", map[string]any{"line": "x"}); r.Success || !strings.Contains(r.Error, "household's rules") {
		t.Errorf("%+v", r)
	}
	if r := h.call("m_alice", "sky_now", nil); !r.Success {
		t.Errorf("%+v", r)
	}
}

// The catalog and the prompt are the member's own; everybody else's turn
// is as before.
func TestMemberPlugins_TurnContext(t *testing.T) {
	h := newMemberPluginHarness(t)
	h.switchOn("m_alice", "log", "diary", "sky")
	ctx, p := h.as("m_alice")
	mp := h.gw.memberPlugins.forTurn(ctx, p)
	if !strings.Contains(mp.Guide, "### diary (this member's own copy") || !strings.Contains(mp.Guide, "### sky (shared") || strings.Contains(mp.Guide, "### log") {
		t.Errorf("guide:\n%s", mp.Guide)
	}
	_, bob := h.as("m_bob")
	if got := ai.MemberPluginsFor(ai.WithMemberPlugins(ctx, mp), bob); len(got.Tools) != 0 {
		t.Error("alice's plugins on bob's turn")
	}
	if got := ai.MemberPluginsFor(ai.WithMemberPlugins(ctx, mp), principal.Owner); len(got.Tools) != 0 {
		t.Error("alice's plugins on the owner's turn")
	}
	_, owner := h.as("owner")
	if got := h.gw.memberPlugins.forTurn(ctx, owner); len(got.Tools) != 0 {
		t.Error("member plugins on an owner turn")
	}
	if n := h.gw.memberPlugins.toolCount("m_alice"); n != len(mp.Tools) {
		t.Errorf("toolCount %d, tools %d", n, len(mp.Tools))
	}
}

// /plugins works the same over a chat channel and a WebSocket, and the
// model sees neither the command nor its code.
func TestMemberPlugins_CommandByChannelAndSocket(t *testing.T) {
	h := newMemberPluginHarness(t)
	h.switchOn("m_alice", "log")
	c := newMemberWSClient("c-alice", "m_alice")
	h.gw.handleWebSocketChat(context.Background(), c, &protocol.ChatMessage{Text: "/plugins accept log"})
	var got string
	for len(c.Send) > 0 {
		var m map[string]any
		_ = json.Unmarshal(<-c.Send, &m)
		if s, ok := m["response"].(string); ok {
			got += s
		}
	}
	m := noticeCode.FindStringSubmatch(got)
	if m == nil {
		t.Fatalf("no notice over the socket: %s", got)
	}
	// The same person answers on Telegram.
	h.gw.handleIncomingMessage(context.Background(), &protocol.IncomingMessage{ChannelID: "telegram", UserID: "7", Principal: "m_alice", Text: "/plugins accept log " + m[1]})
	cs, _ := h.gw.members.PluginConsents("m_alice")
	if !cs["log"].Accepts(pluginNoticeVersion) || cs["log"].Client != "telegram" {
		t.Errorf("%+v", cs)
	}
	if n := len(h.prov.calls()); n != 0 {
		t.Errorf("%d turns reached the model", n)
	}
}

// A reload that closes the entry to members takes it away at once.
func TestMemberPlugins_ReloadClosesEntry(t *testing.T) {
	h := newMemberPluginHarness(t)
	h.switchOn("m_alice", "diary")
	if r := h.call("m_alice", "diary_show", nil); !r.Success {
		t.Fatalf("%+v", r)
	}
	entries := []config.PluginEntry{}
	for _, p := range h.gw.plugins {
		e := p.Entry
		if e.Name == "diary" {
			e.Members = ""
		}
		entries = append(entries, e)
	}
	h.gw.pluginsMu.Lock()
	h.gw.plugins = plugins.Reload(context.Background(), config.PluginsConfig{Entries: entries}, h.root, newTestLogger(), h.gw.plugins)
	h.gw.pluginsMu.Unlock()
	if r := h.call("m_alice", "diary_show", nil); !refused(r) {
		t.Errorf("%+v", r)
	}
	if r := h.call("owner", "diary_show", nil); !r.Success {
		t.Errorf("%+v", r)
	}
}

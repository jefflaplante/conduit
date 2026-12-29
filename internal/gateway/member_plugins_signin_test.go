package gateway

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/principal"
)

// "acct" signs somebody in: it keeps the request it was given and answers
// with a link.
const acctPlugin = `#!/bin/sh
D="${CONDUIT_PLUGIN_DATA:-/nonexistent}"
case "$2" in
manifest) cat <<'JSON'
{"protocol":1,"name":"acct","version":"0.1","description":"An account.","guide":"","sign_in":"sign_in",
 "tools":[{"name":"look","description":"Look.","input_schema":{"type":"object"},"effect":"read"},
          {"name":"sign_in","description":"Sign in.","input_schema":{"type":"object"},"effect":"write","origins":["cli"]}]}
JSON
;;
call) req=$(cat)
  case "$3" in
  sign_in) printf '%s' "$req" > "$D/request"
    case "$req" in
    *refuse*) printf '{"ok":false,"error":"no, see %s"}\n' "$D";;
    *crash*) echo "stderr says $req" >&2; exit 3;;
    *) echo '{"ok":true,"content":"Open https://accounts.example.com/auth?redirect_uri=x&code_challenge=y_z"}';;
    esac;;
  *) echo '{"ok":true,"content":"looked"}';;
  esac;;
*) exit 2;;
esac
`

func signInHarness(t *testing.T) *memberPluginHarness {
	h := newMemberPluginHarness(t, func(es []config.PluginEntry) {
		dir := t.TempDir()
		p := filepath.Join(dir, "acct")
		if err := os.WriteFile(p, []byte(acctPlugin), 0o700); err != nil {
			t.Fatal(err)
		}
		// In place of "priv", which these tests do not use.
		es[3] = config.PluginEntry{Name: "acct", Path: p, PrivateData: true, Members: "own", MemberConsent: true, TimeoutSeconds: 20}
	})
	h.switchOn("m_alice", "acct", "diary")
	return h
}

func TestMemberSignIn(t *testing.T) {
	h := signInHarness(t)
	request := filepath.Join(h.dir("m_alice", "acct"), "request")

	// Not before their yes, and not for somebody without the plugin.
	if got := h.command("m_alice", "/plugins signin acct alice@example.com"); !strings.Contains(got, "/plugins accept acct") {
		t.Errorf("before the yes: %s", got)
	}
	h.accept("m_alice", "acct")
	for _, c := range [][2]string{{"m_bob", "/plugins signin acct x"}, {"m_alice", "/plugins signin diary x"}, {"m_alice", "/plugins signin nothing x"}, {"m_alice", "/plugins signin ../acct x"}} {
		if got := h.command(c[0], c[1]); !strings.Contains(got, "no plugin of that name that you sign in to") {
			t.Errorf("%s, %s: %s", c[0], c[1], got)
		}
	}
	if _, err := os.Stat(request); err == nil {
		t.Fatal("the plugin ran")
	}

	// The text goes to their instance as they typed it, whatever its case.
	got := h.command("m_alice", "/plugins SignIn acct  http://127.0.0.1:1/?state=Ab_c&code=4/x%20Y ")
	if got != "Open https://accounts.example.com/auth?redirect_uri=x&code_challenge=y_z" {
		t.Errorf("answer: %s", got)
	}
	raw, err := os.ReadFile(request)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`state=Ab_c`, `code=4/x%20Y"`, `"origin":"cli"`, `"principal":"m_alice"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("request %s has no %s", raw, want)
		}
	}
	if got := h.command("m_alice", "/plugins signin acct refuse"); !strings.HasPrefix(got, "no, see ") || strings.Contains(got, h.root) {
		t.Errorf("a refusal: %s", got)
	}
	if got := h.command("m_alice", "/plugins signin acct crash"); got != "acct could not answer. Try again." {
		t.Errorf("a crash: %s", got)
	}
	if got := h.command("m_alice", "/plugins signin acct "+strings.Repeat("x", 5000)); !strings.Contains(got, "too long") {
		t.Errorf("a long one: %s", got)
	}
	if got := h.command("m_alice", "/plugins"); !strings.Contains(got, "/plugins signin acct") || strings.Contains(got, "signin diary") {
		t.Errorf("list: %s", got)
	}

	// The audit names the act, not what was sent.
	audit, _ := os.ReadFile(filepath.Join(h.root, "logs", "principals.jsonl"))
	if !strings.Contains(string(audit), `"sign_in"`) || strings.Contains(string(audit), "Ab_c") {
		t.Errorf("audit: %s", audit)
	}

	// A member who lost the plugin loses this too.
	h.switchOn("m_alice", "diary")
	if got := h.command("m_alice", "/plugins signin acct x"); !strings.Contains(got, "no plugin of that name") {
		t.Errorf("after losing it: %s", got)
	}
}

// Nobody's assistant is offered the tool, or can run it by its name.
func TestSignInIsNotTheAgents(t *testing.T) {
	h := signInHarness(t)
	h.accept("m_alice", "acct")
	if names := h.toolNames("m_alice"); !strings.Contains(names, "acct_look") || strings.Contains(names, "sign_in") {
		t.Errorf("alice's tools: %s", names)
	}
	for _, who := range []string{"m_alice", "owner"} {
		ctx, _ := h.as(who)
		res, err := h.reg.ExecuteTool(ctx, "acct_sign_in", map[string]any{"text": "x"})
		if err == nil && (res == nil || res.Success) {
			t.Errorf("%s: %+v", who, res)
		}
	}
	if _, err := os.Stat(filepath.Join(h.dir("m_alice", "acct"), "request")); err == nil {
		t.Error("the tool ran")
	}
}

// Over a WebSocket (Aegis, the TUI) neither the text nor the answer enters
// the conversation; to a chat channel the link goes out unformatted.
func TestMemberSignInLeavesNoTrace(t *testing.T) {
	h := signInHarness(t)
	h.accept("m_alice", "acct")
	p, _ := principal.Member("m_alice")
	c := newMemberWSClient("c1", "m_alice")
	sess, err := h.gw.sessions.GetOrCreatePrincipalSession("principal:"+p.ID, "ws", p.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx, _ := h.as("m_alice")
	h.gw.handleWebSocketCommandFromChat(ctx, c, "ws", "principal:m_alice", sess.Key, "/plugins signin acct code=Secret_1")
	found := false
	for end := time.Now().Add(2 * time.Second); !found && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		for _, f := range frames(c) {
			found = found || strings.Contains(f, "code_challenge=y_z")
		}
	}
	if !found {
		t.Error("no answer")
	}
	msgs, err := h.gw.sessions.GetMessages(sess.Key, 100)
	if err != nil || len(msgs) != 0 {
		t.Errorf("messages %v, %v", msgs, err)
	}
}

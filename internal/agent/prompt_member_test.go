package agent

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/ai"
	"conduit/internal/config"
	"conduit/internal/principal"
	"conduit/internal/sessions"
	"conduit/internal/workspace"
)

var updateMemberGolden = flag.Bool("update-member-golden", false, "rewrite testdata/prompt_member_golden.txt")

// memberCanaryWorkspace writes an owner workspace whose every file but
// SOUL.md carries a canary that must never reach a member's prompt.
func memberCanaryWorkspace(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{
		"SOUL.md":                 "Synthetic soul: dry wit, short answers.\n",
		"USER.md":                 "CANARY-OWNER-USER Rex lives at Acme street.\n",
		"AGENTS.md":               "CANARY-OWNER-AGENTS\n",
		"TOOLS.md":                "CANARY-OWNER-TOOLS\n",
		"MEMORY.md":               "CANARY-OWNER-MEMORY\n",
		"memory/2026-01-01.md":    "CANARY-OWNER-DAILY\n",
		"memory/jules-state.json": `{"written_at":"2026-01-01T08:00:00Z","working_on":"CANARY-OWNER-STATE","open_loops":["CANARY-OWNER-LOOP"]}`,
	} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func newMemberTestBuilder(t *testing.T, wsDir string) *PromptBuilder {
	t.Helper()
	tools := []ai.Tool{
		{Name: "Bash"}, {Name: "Read"}, {Name: "MemorySearch"}, {Name: "Brain"}, {Name: "Gateway"},
		{Name: "Message"}, {Name: "SessionsSpawn"}, {Name: "MQTT"}, {Name: "Tts"}, {Name: "skill_email"},
		{Name: "WebSearch"}, {Name: "WebFetch"}, {Name: "StatusUpdate"}, {Name: "Canvas"}, {Name: "Widget"},
		{Name: "Notes"},
	}
	pb := NewPromptBuilder("conduit", "helpful assistant",
		config.AgentEmail{Address: "agent@example.com", DisplayName: "CANARY-OWNER-EMAIL"},
		IdentityConfig{APIKeyIdentity: "You are Conduit."},
		AgentCapabilities{}, tools,
		workspace.NewWorkspaceContext(wsDir), nil, nil, nil, nil, "UTC", "websocket", nil)
	pb.SetClock(func() time.Time { return time.Date(2026, 9, 28, 14, 30, 0, 0, time.UTC) })
	return pb
}

// ownerSectionHeadings must never appear in a member's prompt.
var ownerSectionHeadings = []string{
	"## USER.md", "## MEMORY.md", "## AGENTS.md", "## TOOLS.md", "## memory/", "## Session State",
	"## Memory", "## Brain", "## Situation Awareness", "## Heartbeat", "## Messaging", "## Email",
	"## Workspace", "## Skills", "## MQTT", "## Documentation", "## Conduit CLI", "## Gateway Tool",
	"## Model Aliases", "## Reactions", "## Topic", "## Voice", "host=", "repo=", "os=", "node=",
}

// TestMemberPromptGolden pins a member's system prompt (multi-user design
// 5.4, test 7.2.5). Regenerate intentionally with
//
//	go test ./internal/agent/ -run TestMemberPromptGolden -update-member-golden
func TestMemberPromptGolden(t *testing.T) {
	wsDir := memberCanaryWorkspace(t)
	ana, _ := principal.Member("m_ana")
	ctx := principal.WithDisplayName(principal.With(context.Background(), ana), "Ana")

	var b strings.Builder
	for _, tc := range []struct {
		name     string
		ctx      context.Context
		session  *sessions.Session
		noMemory bool // phase 1 catalog: no memory tools
	}{
		{"member_turn", ctx, sessionWithModel("claude-sonnet-4-6"), false},
		// A path with no turn principal (a side call) on a session recorded
		// as a member's still gets the member prompt.
		{"member_session_no_ctx", context.Background(), &sessions.Session{
			Key: "ws_m_ana", ChannelID: "websocket", UserID: "principal:m_ana",
			Context: map[string]string{"model": "claude-sonnet-4-6", sessions.ContextPrincipal: "m_ana"},
		}, false},
		{"member_small_context", ctx, sessionWithModel("mistral"), false},
		{"member_no_memory_tools", ctx, sessionWithModel("claude-sonnet-4-6"), true},
	} {
		pb := newMemberTestBuilder(t, wsDir)
		pb.SetMemberMemory(fakeMemberMemory{})
		if tc.noMemory {
			var kept []ai.Tool
			for _, tl := range pb.tools {
				if tl.Name != "Notes" && tl.Name != "Brain" && tl.Name != "MemorySearch" {
					kept = append(kept, tl)
				}
			}
			pb.tools = kept
		}
		blocks, err := pb.Build(tc.ctx, tc.session, false)
		if err != nil {
			t.Fatal(err)
		}
		for i, blk := range blocks {
			fmt.Fprintf(&b, "===== %s block %d dynamic=%v =====\n", tc.name, i, blk.Dynamic)
			b.WriteString(strings.ReplaceAll(blk.Text, wsDir, "<WORKSPACE>"))
			b.WriteString("\n")
		}
	}
	got := b.String()

	if strings.Contains(got, "CANARY") {
		t.Fatalf("an owner canary reached the member prompt:\n%s", got)
	}
	for _, h := range ownerSectionHeadings {
		if strings.Contains(got, h) {
			t.Errorf("member prompt contains owner section %q", h)
		}
	}
	for _, want := range []string{"## Member Context", "Ana, a member of this household", "Synthetic soul",
		"Tools: MemorySearch, Brain, WebSearch, WebFetch, StatusUpdate, Canvas, Widget, Notes\n",
		"Tools: WebSearch, WebFetch, StatusUpdate, Canvas, Widget\n", "## Member Memory",
		"Synthetic profile: prefers tea.", "prefs.units: metric", "You keep no memory between conversations"} {
		if !strings.Contains(got, want) {
			t.Errorf("member prompt lacks %q", want)
		}
	}
	for _, denied := range []string{"Bash", "SessionsSpawn", "skill_"} {
		if strings.Contains(got, denied) {
			t.Errorf("member prompt names owner tool %q", denied)
		}
	}

	path := filepath.Join("testdata", "prompt_member_golden.txt")
	if *updateMemberGolden {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden (run with -update-member-golden to create): %v\n----- generated -----\n%s----- end -----", err, got)
	}
	if got != string(want) {
		t.Fatalf("member prompt differs from golden\n----- generated -----\n%s----- end -----", got)
	}
}

// The owner's prompt is unchanged by the member work: an owner turn on an
// owner session builds the same text with and without the principal on
// the context (TestPromptGolden pins the text itself), never reads member
// memory, and never names the member-only Notes tool.
func TestOwnerPromptUnaffectedByPrincipal(t *testing.T) {
	wsDir := memberCanaryWorkspace(t)
	pb := newMemberTestBuilder(t, wsDir)
	spy := &spyMemberMemory{}
	pb.SetMemberMemory(spy)
	s := sessionWithModel("claude-sonnet-4-6")
	plain, _ := pb.Build(context.Background(), s, false)
	owner, _ := pb.Build(principal.With(context.Background(), principal.Owner), s, false)
	if len(plain) != len(owner) {
		t.Fatalf("block count differs")
	}
	for i := range plain {
		if plain[i].Text != owner[i].Text {
			t.Fatalf("block %d differs with the owner principal on ctx", i)
		}
	}
	if !strings.Contains(plain[0].Text, "CANARY-OWNER-USER") {
		t.Fatal("owner prompt lost USER.md")
	}
	for _, blk := range append(plain, owner...) {
		if strings.Contains(blk.Text, "Notes") || strings.Contains(blk.Text, "Member Memory") {
			t.Fatalf("owner prompt names member memory:\n%s", blk.Text)
		}
	}
	if spy.calls != 0 {
		t.Fatalf("owner prompt read member memory %d times", spy.calls)
	}
}

// fakeMemberMemory answers only for m_ana; anyone else's data is a canary
// that must never reach Ana's prompt.
type fakeMemberMemory struct{}

func (fakeMemberMemory) MemberProfile(_ context.Context, p principal.Principal) string {
	if p.ID == "m_ana" {
		return "Synthetic profile: prefers tea."
	}
	return "CANARY-MEMBER-OTHER-PROFILE"
}

func (fakeMemberMemory) MemberHighlights(_ context.Context, p principal.Principal, _ int) []MemberFact {
	if p.ID == "m_ana" {
		return []MemberFact{{Key: "prefs.units", Value: "metric"}}
	}
	return []MemberFact{{Key: "x", Value: "CANARY-MEMBER-OTHER-FACT"}}
}

type spyMemberMemory struct{ calls int }

func (s *spyMemberMemory) MemberProfile(context.Context, principal.Principal) string {
	s.calls++
	return "CANARY-MEMBER-PROFILE"
}

func (s *spyMemberMemory) MemberHighlights(context.Context, principal.Principal, int) []MemberFact {
	s.calls++
	return []MemberFact{{Key: "k", Value: "CANARY-MEMBER-FACT"}}
}

// The agent's prompt cache never serves an owner prompt to a member turn
// on the same session key, or the reverse.
func TestPromptCacheKeySeparatesMembers(t *testing.T) {
	wsDir := memberCanaryWorkspace(t)
	a := &ConduitAgentWithIntegration{}
	a.promptBuilder = newMemberTestBuilder(t, wsDir)
	s := sessionWithModel("claude-sonnet-4-6")
	ownerBlocks, err := a.BuildSystemPrompt(principal.With(context.Background(), principal.Owner), s)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ownerBlocks[0].Text, "CANARY-OWNER-USER") {
		t.Fatal("owner prompt lacks USER.md")
	}
	ana, _ := principal.Member("m_ana")
	memberBlocks, err := a.BuildSystemPrompt(principal.With(context.Background(), ana), s)
	if err != nil {
		t.Fatal(err)
	}
	for _, blk := range memberBlocks {
		if strings.Contains(blk.Text, "CANARY") {
			t.Fatal("member turn was served the owner's cached prompt")
		}
	}
}

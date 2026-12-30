package plugins

import (
	"context"
	"strings"
	"testing"
	"time"

	"conduit/internal/approval"
	"conduit/internal/principal"
	"conduit/internal/tools/types"
)

type fakeApprover struct {
	action approval.Action
	exec   approval.ExecuteFunc
	asks   int
}

func (f *fakeApprover) Request(_ context.Context, a approval.Action, e approval.ExecuteFunc) (*approval.Ticket, error) {
	f.asks++
	f.action, f.exec = a, e
	return &approval.Ticket{ID: "apr_x", Code: "ABC234", Fingerprint: a.Fingerprint, ExpiresAt: time.Now().Add(time.Minute)}, nil
}

func ownerTool(t *testing.T, f approval.Requester) *PluginTool {
	t.Helper()
	echo := loaded(t, fakeEntry(t, "owner")).Tools()[0].(*PluginTool)
	echo.SetToolServices(&types.ToolServices{Approvals: f})
	return echo
}

func liveOwner() context.Context {
	return approval.WithInteractiveOrigin(principal.With(context.Background(), principal.Owner),
		approval.Origin{Source: "telegram", ChannelID: "c", UserID: "u", SessionKey: "s"})
}

func TestOwnerOrigin(t *testing.T) {
	for _, tc := range []struct {
		origins []string
		want    string
	}{
		{nil, ""},                              // anyone: the agent calls it directly
		{[]string{OriginAgent, OriginCLI}, ""}, // the agent is listed
		{[]string{OriginTap, OriginCLI}, OriginTap},
		{[]string{OriginCLI}, OriginCLI},
		{[]string{OriginDevice}, ""}, // not the owner's hand: stays refused
		{[]string{OriginTimer, OriginDevice}, ""},
	} {
		if got := (Tool{Origins: tc.origins}).ownerOrigin(); got != tc.want {
			t.Errorf("%v: %q, want %q", tc.origins, got, tc.want)
		}
	}
}

// The agent's call to an owner's tool does not run: the owner is asked,
// and only their approval runs it, once, as their own origin with the
// arguments they were shown.
func TestOwnerToolRunsOnlyAfterApproval(t *testing.T) {
	f := &fakeApprover{}
	echo := ownerTool(t, f)
	if !echo.OwnerApproved() || !strings.Contains(echo.Description(), "owner is asked to approve each call") {
		t.Fatalf("description = %q", echo.Description())
	}
	args := map[string]any{"text": "hi"}
	res, err := echo.Execute(liveOwner(), args)
	if err != nil || !res.Success || res.Data["approval_status"] != "pending" || !strings.Contains(res.Content, "NOT RUN YET") {
		t.Fatalf("request: %+v %v", res, err)
	}
	if strings.Contains(res.Content, "echo:") || strings.Contains(res.Content, "ABC234") {
		t.Fatalf("ran before approval, or leaked the code: %q", res.Content)
	}
	if f.action.Kind != ApprovalKind || !strings.Contains(f.action.Title, "fake_echo") {
		t.Fatalf("action = %+v", f.action)
	}
	var shown string
	for _, fl := range f.action.Fields {
		if fl.Name == "Arguments" {
			shown = fl.Value
		}
	}
	if shown != `{"text":"hi"}` {
		t.Errorf("arguments shown = %q", shown)
	}

	// Changing the map afterwards changes nothing that runs.
	args["text"] = "changed"
	out, err := f.exec(context.Background(), approval.Ticket{Fingerprint: f.action.Fingerprint})
	if err != nil {
		t.Fatalf("approved run: %v", err)
	}
	want := "echo: hi origin=cli principal=owner interactive=false attended=true root=agent"
	if out != want {
		t.Errorf("approved run = %q, want %q", out, want)
	}
}

// A turn nobody is in cannot ask, so the agent can never run an owner's
// tool by itself: it is refused with nothing asked and nothing run.
func TestOwnerToolRefusedWhenNobodyIsThere(t *testing.T) {
	m := approval.NewManager(approval.Config{})
	echo := ownerTool(t, m)
	for _, src := range []string{"heartbeat", "cron", "subagent"} {
		ctx := approval.WithNonInteractive(principal.With(context.Background(), principal.Owner), src)
		res, err := echo.Execute(ctx, map[string]any{"text": "x"})
		if err != nil || res.Success || res.Data["approval_status"] != "refused_noninteractive" {
			t.Fatalf("%s: %+v %v", src, res, err)
		}
	}
	// No origin at all (MCP, an unknown caller) fails closed too.
	res, _ := echo.Execute(principal.With(context.Background(), principal.Owner), map[string]any{"text": "x"})
	if res.Success {
		t.Fatalf("no origin: %+v", res)
	}
}

// Taps and the command line call the tool as before: no approval.
func TestOwnerToolDirectForOwnerOrigins(t *testing.T) {
	f := &fakeApprover{}
	echo := ownerTool(t, f)
	res, err := echo.plugin.Call(context.Background(), "echo", map[string]any{"text": "x"}, CallContext{Origin: OriginCLI})
	if err != nil || !res.OK || f.asks != 0 {
		t.Fatalf("cli: %+v %v asks=%d", res, err, f.asks)
	}
}

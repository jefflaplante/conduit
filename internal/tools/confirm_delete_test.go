package tools

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"conduit/internal/ai"
	"conduit/internal/approval"
	"conduit/internal/config"
	"conduit/internal/tools/types"
)

func TestDeletingCommand(t *testing.T) {
	ws := t.TempDir()
	deletes := map[string]string{
		"rm notes.md":                                "rm",
		"/bin/rm -rf ./old":                          "rm",
		"cd notes && rm -- -draft.md":                "rm",
		"sudo rm a":                                  "rm",
		"FOO=1 env BAR=2 rm a":                       "rm",
		"for f in *.md; do rm \"$f\"; done":          "rm",
		"echo $(rm a)":                               "rm",
		`sh -c "ls; rm a"`:                           "rm",
		"rmdir old":                                  "rmdir",
		"unlink a":                                   "unlink",
		"shred -u a":                                 "shred",
		"ls | xargs rm":                              "rm",
		"ls | xargs -n 1 rm -f":                      "rm",
		"find . -name '*.bak' -delete":               "find -delete",
		"find . -type f -exec rm {} \\;":             "find -exec rm",
		"find . -exec sh -c 'rm \"$1\"' _ {} +":      "find -exec rm",
		"git clean -fd":                              "git clean",
		"git -C repo clean -fdx":                     "git clean",
		"rsync -a --delete a/ b/":                    "rsync --delete",
		"bash <<EOF\nrm a\nEOF":                      "a delete command",
		"$CMD x; rm a 'unterminated":                 "a delete command",
		"rm /etc/hosts-copy":                         "rm",
		"rm /tmp":                                    "rm",
		"rm /tmp/*":                                  "rm",
		"rm -rf /tmp/../home/x":                      "rm",
		"rm -rf /tmp/$DIR":                           "rm",
		"rm /tmp/a`echo /../../etc/x`":               "rm",
		"rm " + filepath.Join(ws, "a.md"):            "rm",
		"rm /tmp/conduit-scratch-a ./notes/keep.txt": "rm",
	}
	for cmd, want := range deletes {
		assert.Equal(t, want, deletingCommand(cmd, ws), cmd)
	}
	for _, cmd := range []string{
		"ls -la", "grep -rn 'rm ' .", `echo "rm -rf old"`, "git rm --help", "man rm", "command -v rm", "rm --help",
		"git clean -n", "git clean -fdn", "rsync -an --delete a/ b/", "find . -name rm", "find . -exec grep rm {} +",
		"npm run build", "git commit -m 'rm old files'", "cat > notes.md <<'EOF'\nrm a\nEOF",
		"rm /tmp/conduit-scratch-a", "rm -rf /tmp/conduit-scratch-a /tmp/conduit-scratch-b",
	} {
		assert.Empty(t, deletingCommand(cmd, ws), cmd)
	}
}

func TestDeletingCommandTempSymlink(t *testing.T) {
	dir := t.TempDir()
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	link := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(home, link))
	ws := t.TempDir()
	assert.Equal(t, "rm", deletingCommand("rm "+filepath.Join(link, "a"), ws), "a link out of the temporary directory")
	assert.Empty(t, deletingCommand("rm "+link, ws), "the link itself lies in it")
}

// heldRequester keeps the approved run for the test to call.
type heldRequester struct {
	action approval.Action
	exec   approval.ExecuteFunc
	calls  int
}

func (h *heldRequester) Request(_ context.Context, a approval.Action, exec approval.ExecuteFunc) (*approval.Ticket, error) {
	h.calls++
	h.action, h.exec = a, exec
	return &approval.Ticket{ID: "apr_test", Code: "ABC234", Fingerprint: a.Fingerprint}, nil
}

func (h *heldRequester) approve() (string, error) {
	return h.exec(context.Background(), approval.Ticket{Fingerprint: h.action.Fingerprint})
}

func deleteTestTool(t *testing.T, r approval.Requester) (types.Tool, string) {
	t.Helper()
	dir := t.TempDir()
	reg := NewRegistry(config.ToolsConfig{
		EnabledTools: []string{"Bash"},
		Sandbox:      config.SandboxConfig{WorkspaceDir: dir, AllowedPaths: []string{dir}},
	})
	reg.SetServices(&types.ToolServices{Approvals: r})
	tool, ok := reg.getTool("Bash")
	require.True(t, ok)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.md"), []byte("x"), 0o600))
	return tool, dir
}

func liveCtx() context.Context {
	return approval.WithInteractiveOrigin(context.Background(), approval.Origin{
		Source: "tui", ChannelID: "tui", UserID: "u1", SessionKey: "tui_u1",
		Notify: func(context.Context, approval.Notice) error { return nil },
	})
}

func TestBashDeleteWaitsForOwner(t *testing.T) {
	req := &heldRequester{}
	bash, dir := deleteTestTool(t, req)
	args := map[string]interface{}{"command": "rm a.md && echo gone"}

	res, err := bash.Execute(liveCtx(), args)
	require.NoError(t, err)
	assert.Contains(t, res.Content, "NOT RUN YET")
	assert.FileExists(t, filepath.Join(dir, "a.md"))
	assert.Equal(t, "bash.delete", req.action.Kind)
	assert.Equal(t, "rm a.md && echo gone", req.action.Fields[0].Value)

	// What runs is what was shown, whatever happens to the arguments.
	args["command"] = "echo changed"
	out, err := req.approve()
	require.NoError(t, err)
	assert.Equal(t, "gone\n", out)
	assert.NoFileExists(t, filepath.Join(dir, "a.md"))

	// A failing command reports its output.
	_, err = bash.Execute(liveCtx(), map[string]interface{}{"command": "rm a.md"})
	require.NoError(t, err)
	_, err = req.approve()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "a.md")

	// Commands that delete nothing are not held.
	res, err = bash.Execute(liveCtx(), map[string]interface{}{"command": "echo hi"})
	require.NoError(t, err)
	assert.Equal(t, "hi\n", res.Content)
	assert.Equal(t, 2, req.calls)
}

func TestBashDeleteWithoutAPerson(t *testing.T) {
	manager := approval.NewManager(approval.Config{})
	defer manager.Close()
	for source, runs := range map[string]bool{
		"cron": true, "heartbeat": true, "tap": true,
		"subagent": false, "wake:mqtt": false, "mcp": false, "": false,
	} {
		bash, dir := deleteTestTool(t, manager)
		ctx := context.Background()
		if source != "" {
			ctx = approval.WithNonInteractive(ctx, source)
		}
		res, err := bash.Execute(ctx, map[string]interface{}{"command": "rm a.md"})
		require.NoError(t, err)
		assert.Equal(t, runs, res.Success, "origin %q", source)
		_, statErr := os.Stat(filepath.Join(dir, "a.md"))
		assert.Equal(t, runs, os.IsNotExist(statErr), "origin %q", source)
	}
}

func TestLedgerPendingApprovalBacksNothing(t *testing.T) {
	bash, _ := deleteTestTool(t, &heldRequester{})
	args := map[string]interface{}{"command": "rm a.md"}
	res, err := bash.Execute(liveCtx(), args)
	require.NoError(t, err)
	rec, ok := ledgerRecord(&ExecutionResult{ToolCall: &ai.ToolCall{Name: "Bash", Args: args}, Result: res})
	require.True(t, ok)
	assert.False(t, rec.OK)
	assert.Contains(t, rec.Err, "awaiting the owner's approval")
	assert.NotEmpty(t, ai.UnbackedClaim("I deleted a.md.", []ai.ToolRecord{rec}))
}

type jobsGateway struct {
	schedOnlyGateway
	stopped []string
}

func (g *jobsGateway) ListJobs() []*types.SchedulerJob { return g.jobs }
func (g *jobsGateway) CancelJob(id string) error {
	g.stopped = append(g.stopped, "cancel "+id)
	return nil
}
func (g *jobsGateway) DisableJob(id string) error {
	g.stopped = append(g.stopped, "disable "+id)
	return nil
}

func TestCronStopWaitsForOwner(t *testing.T) {
	for _, tc := range []struct{ action, title, stopped string }{
		{"cancel", `Cancel job "Job A"`, "cancel a1"},
		{"disable", `Disable job "Job A"`, "disable a1"},
		{"heartbeat_disable", `Disable job "Beat"`, "disable heartbeat_1"},
	} {
		t.Run(tc.action, func(t *testing.T) {
			gw := &jobsGateway{}
			gw.jobs = []*types.SchedulerJob{
				{ID: "a1", Name: "Job A", Schedule: "0 9 * * *", Command: "say hello", Enabled: true},
				{ID: "b1", Name: "Job B", Schedule: "0 9 * * *", Command: "say bye"},
				{ID: "heartbeat_1", Name: "Beat", Schedule: "*/30 * * * *", Command: "HEARTBEAT", Enabled: true},
			}
			req := &heldRequester{}
			reg := NewRegistry(config.ToolsConfig{EnabledTools: []string{"Cron"}})
			reg.SetServices(&types.ToolServices{Gateway: gw, Approvals: req})
			cron, ok := reg.getTool("Cron")
			require.True(t, ok)
			args := map[string]interface{}{"action": tc.action, "jobId": "a1"}

			res, err := cron.Execute(liveCtx(), args)
			require.NoError(t, err)
			assert.Contains(t, res.Content, "NOT RUN YET")
			assert.Equal(t, tc.title, req.action.Title)
			assert.Empty(t, gw.stopped)
			_, err = req.approve()
			require.NoError(t, err)
			assert.Equal(t, []string{tc.stopped}, gw.stopped)

			// A job edited while the owner was deciding is left alone.
			gw.stopped = nil
			for _, j := range gw.jobs {
				cp := *j
				cp.Command += " again"
				*j = cp
			}
			_, err = req.approve()
			require.ErrorContains(t, err, "changed since you were asked")
			assert.Empty(t, gw.stopped)

			// The owner's scheduled work is not asked.
			res, err = cron.Execute(approval.WithNonInteractive(context.Background(), "cron"), args)
			require.NoError(t, err)
			assert.True(t, res.Success)
			assert.Equal(t, []string{tc.stopped}, gw.stopped)
			assert.Equal(t, 1, req.calls)
		})
	}
}

package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"conduit/internal/ai"
	"conduit/internal/config"
	"conduit/internal/taskrun"
	"conduit/internal/tools/core"
)

// runBench drives the tool loop with a scripted model.
type runBench struct {
	t      *testing.T
	engine *ExecutionEngine
	run    *taskrun.Run
	ctx    context.Context
	model  *scriptedModel
	bash   func(cmd string) *ToolResult
}

// scriptedModel answers each call with reply(n, req), n from 1.
type scriptedModel struct {
	reply func(n int, req *ai.GenerateRequest) (*ai.GenerateResponse, error)
	reqs  []*ai.GenerateRequest
}

func (m *scriptedModel) Name() string { return "scripted" }
func (m *scriptedModel) GenerateResponse(_ context.Context, req *ai.GenerateRequest) (*ai.GenerateResponse, error) {
	m.reqs = append(m.reqs, req)
	return m.reply(len(m.reqs), req)
}

func newRunBench(t *testing.T, maxChains int) *runBench {
	b := &runBench{t: t, run: taskrun.New(nil, ""), model: &scriptedModel{}}
	b.bash = func(string) *ToolResult { return &ToolResult{Success: true, Content: "ok"} }
	reg := NewMockRegistry()
	for _, name := range []string{"Read", "Edit", "Bash", "Tasks", "SessionsSpawn"} {
		name := name
		reg.AddTool(&MockTool{name: name, executeFunc: func(ctx context.Context, args map[string]interface{}) (*ToolResult, error) {
			switch name {
			case "Bash":
				cmd, _ := args["command"].(string)
				return b.bash(cmd), nil
			case "Tasks":
				return core.NewTasksTool().Execute(ctx, args)
			case "Read":
				return &ToolResult{Success: true, Content: strings.Repeat("line of the file\n", 60)}, nil
			}
			return &ToolResult{Success: true, Content: "edited"}, nil
		}})
	}
	b.engine = NewExecutionEngine(reg, 4, time.Minute, maxChains)
	b.ctx = taskrun.With(context.Background(), b.run)
	return b
}

var benchCallID int

func call(name string, kv ...string) ai.ToolCall {
	benchCallID++
	args := map[string]interface{}{}
	for i := 0; i < len(kv); i += 2 {
		args[kv[i]] = kv[i+1]
	}
	return ai.ToolCall{ID: fmt.Sprintf("c%d", benchCallID), Name: name, Args: args}
}

func calls(cs ...ai.ToolCall) *ai.GenerateResponse { return &ai.GenerateResponse{ToolCalls: cs} }
func says(s string) *ai.GenerateResponse           { return &ai.GenerateResponse{Content: s} }

func (b *runBench) do(first *ai.GenerateResponse, rest ...*ai.GenerateResponse) *ConversationResponse {
	b.t.Helper()
	if b.model.reply == nil {
		b.model.reply = func(n int, _ *ai.GenerateRequest) (*ai.GenerateResponse, error) {
			if n > len(rest) {
				b.t.Fatalf("model called %d times, %d replies scripted", n, len(rest))
			}
			return rest[n-1], nil
		}
	}
	req := &ai.GenerateRequest{Messages: []ai.ChatMessage{{Role: "user", Content: "do it"}},
		Tools: []ai.Tool{{Name: "Read"}, {Name: "Edit"}, {Name: "Bash"}, {Name: "Tasks"}, {Name: "SessionsSpawn"}}}
	res, err := b.engine.HandleToolCallFlow(b.ctx, b.model, req, first)
	if err != nil {
		b.t.Fatal(err)
	}
	return res
}

func lastText(req *ai.GenerateRequest) string { return req.Messages[len(req.Messages)-1].Content }

func setTasks(texts ...interface{}) ai.ToolCall {
	c := call("Tasks")
	c.Args["set"] = texts
	return c
}

func endTask(n int, status, note string) ai.ToolCall {
	c := call("Tasks")
	c.Args["update"] = []interface{}{map[string]interface{}{"id": float64(n), "status": status, "note": note}}
	return c
}

func TestRun_OpenTasksSendReplyBack(t *testing.T) {
	b := newRunBench(t, 25)
	res := b.do(calls(setTasks("look", "report")),
		says("All good."),
		calls(endTask(1, "done", ""), endTask(2, "done", "")),
		says("Looked and reported."))
	if res.Content != "Looked and reported." {
		t.Errorf("content %q", res.Content)
	}
	if got := lastText(b.model.reqs[1]); !strings.Contains(got, "still open") || !strings.Contains(got, "2. [ ] report") {
		t.Errorf("no finish check: %q", got)
	}
}

func TestRun_FinishCheckIsNotRepeatedWithoutProgress(t *testing.T) {
	b := newRunBench(t, 25)
	res := b.do(calls(setTasks("look", "report")), says("Done I think."), says("I could not finish the report."))
	if res.Content != "I could not finish the report." {
		t.Errorf("content %q", res.Content)
	}
}

func TestRun_QuestionToTheUserIsAccepted(t *testing.T) {
	b := newRunBench(t, 25)
	b.do(calls(setTasks("look", "report")), says("Two layouts fit.\n\nWhich one do you want?"))
}

func TestRun_ChangedCodeMustBeChecked(t *testing.T) {
	b := newRunBench(t, 25)
	first := true
	b.bash = func(string) *ToolResult {
		if first {
			first = false
			return &ToolResult{Success: true, Content: "--- FAIL: TestX\nFAIL\tpkg"} // piped through tail
		}
		return &ToolResult{Success: true, Content: "ok pkg"}
	}
	res := b.do(calls(call("Edit", "path", "a.go")),
		says("Changed it."),
		calls(call("Bash", "command", "go test ./... | tail -5")),
		calls(call("Edit", "path", "a.go", "n", "2")),
		says("Fixed the test."),
		calls(call("Bash", "command", "go test ./... | tail -5", "n", "2")),
		says("Changed it and the tests pass."))
	if res.Content != "Changed it and the tests pass." {
		t.Errorf("content %q", res.Content)
	}
	if got := lastText(b.model.reqs[1]); !strings.Contains(got, "ran nothing that checks it") {
		t.Errorf("first check: %q", got)
	}
	if got := lastText(b.model.reqs[4]); !strings.Contains(got, "last check failed") {
		t.Errorf("second check: %q", got)
	}
	if s := b.run.Snapshot(); !s.CheckOK || len(s.Files) != 1 {
		t.Errorf("run %+v", s)
	}
}

func TestRun_SubAgentKeepsTasksOpenButNotCodeUnchecked(t *testing.T) {
	b := newRunBench(t, 25)
	b.do(calls(setTasks("survey", "report"), call("SessionsSpawn", "label", "survey")), says("The survey is running."))

	b = newRunBench(t, 25)
	b.do(calls(setTasks("survey", "fix"), call("SessionsSpawn", "label", "survey")),
		calls(call("Edit", "path", "a.go")),
		says("Fixed."),
		calls(call("Bash", "command", "go test ./...")),
		says("Fixed and tested; the survey is running."))
	if got := lastText(b.model.reqs[2]); !strings.Contains(got, "ran nothing that checks it") || strings.Contains(got, "still open") {
		t.Errorf("finish check: %q", got)
	}
}

func TestRun_DocChangeNeedsNoCheck(t *testing.T) {
	b := newRunBench(t, 25)
	b.do(calls(call("Edit", "path", "README.md")), says("Updated."))
}

func TestRun_RepeatedReadIsPointedBack(t *testing.T) {
	b := newRunBench(t, 25)
	b.do(calls(call("Read", "path", "a.go")), calls(call("Read", "path", "a.go")), calls(call("Read", "path", "a.go")), says("Read it."))
	if got := lastText(b.model.reqs[1]); !strings.Contains(got, "same as for your identical call in step 1") {
		t.Errorf("second read: %q", got)
	}
	third := b.model.reqs[2].Messages
	full := 0
	for _, m := range third {
		if m.Role == "tool" && strings.Contains(m.Content, "line of the file") {
			full++
		}
	}
	if full != 2 {
		t.Errorf("a repeat after the pointer must get the file again, got %d full results", full)
	}
}

func TestRun_NothingNewTripsTheBreaker(t *testing.T) {
	b := newRunBench(t, 50)
	hinted := false
	b.model.reply = func(n int, req *ai.GenerateRequest) (*ai.GenerateResponse, error) {
		hinted = hinted || strings.Contains(lastText(req), "brought nothing new")
		if strings.Contains(lastText(req), "This run stops here") {
			return says("Read a.go. Nothing else is done."), nil
		}
		return calls(call("Read", "path", "a.go")), nil
	}
	res := b.do(calls(call("Read", "path", "a.go")))
	if !hinted || len(b.model.reqs) > staleStop+2 {
		t.Errorf("hinted %v after %d calls", hinted, len(b.model.reqs))
	}
	if !strings.HasPrefix(res.Content, "Read a.go.") || !strings.Contains(res.Content, "continue") || len(res.Ledger) == 0 {
		t.Errorf("hand-off %q", res.Content)
	}
}

func TestRun_FinishedWorkEarnsRoundsUpToTheCeiling(t *testing.T) {
	b := newRunBench(t, 5)
	b.model.reply = func(n int, req *ai.GenerateRequest) (*ai.GenerateResponse, error) {
		if strings.Contains(lastText(req), "This run stops here") {
			return nil, errors.New("model is gone")
		}
		return calls(call("Edit", "path", fmt.Sprintf("f%d.md", n))), nil
	}
	res := b.do(calls(call("Edit", "path", "f0.md")))
	if res.ChainDepth != 5*runMaxRoundsFactor {
		t.Errorf("stopped at %d", res.ChainDepth)
	}
	// The model could not write the hand-off: the gateway's record does.
	if !strings.Contains(res.Content, "f19.md") || !strings.Contains(res.Content, "limit of 20 steps") {
		t.Errorf("record %q", res.Content)
	}
	if b.run.Snapshot().Stopped == "" {
		t.Error("the run must say it was stopped")
	}
}

func TestRun_ReadingAloneEarnsNoRounds(t *testing.T) {
	b := newRunBench(t, 5)
	b.model.reply = func(n int, req *ai.GenerateRequest) (*ai.GenerateResponse, error) {
		if last := req.Messages[len(req.Messages)-1]; strings.Contains(last.Content, "This run stops here") {
			if prev := req.Messages[len(req.Messages)-2]; prev.Role != "tool" || !prev.IsError {
				t.Errorf("the pending call has no result: %+v", prev)
			}
			return says("Read some files."), nil
		}
		return calls(call("Read", "path", fmt.Sprint(n))), nil
	}
	if res := b.do(calls(call("Read", "path", "x"))); res.ChainDepth != 5 {
		t.Errorf("stopped at %d", res.ChainDepth)
	}
}

func TestRun_MemberCapIsHard(t *testing.T) {
	b := newRunBench(t, 25)
	b.ctx = WithMaxToolRounds(b.ctx, 3)
	b.model.reply = func(n int, req *ai.GenerateRequest) (*ai.GenerateResponse, error) {
		if strings.Contains(lastText(req), "This run stops here") {
			return says("Stopped."), nil
		}
		return calls(call("Edit", "path", fmt.Sprintf("f%d.md", n))), nil
	}
	if res := b.do(calls(call("Edit", "path", "f.md"))); res.ChainDepth != 3 {
		t.Errorf("stopped at %d", res.ChainDepth)
	}
}

func TestRun_HandsOffBeforeItsDeadline(t *testing.T) {
	b := newRunBench(t, 1000)
	ctx, cancel := context.WithTimeout(b.ctx, time.Second)
	defer cancel()
	b.ctx = ctx
	b.model.reply = func(n int, req *ai.GenerateRequest) (*ai.GenerateResponse, error) {
		if strings.Contains(lastText(req), "This run stops here") {
			return says("Out of time; two files left."), nil
		}
		time.Sleep(50 * time.Millisecond)
		return calls(call("Edit", "path", fmt.Sprintf("f%d.md", n))), nil
	}
	if res := b.do(calls(call("Edit", "path", "f.md"))); ctx.Err() != nil || !strings.Contains(res.Content, "two files left") {
		t.Errorf("ctx %v content %q", ctx.Err(), res.Content)
	}
}

func TestRun_LateMessageIsRead(t *testing.T) {
	b := newRunBench(t, 25)
	n := 0
	b.ctx = WithLateSteering(WithSteeringSource(b.ctx, func(context.Context) []string {
		if n++; n == 2 { // after the round: nothing; before the end: one
			return []string{"also do B"}
		}
		return nil
	}))
	if res := b.do(calls(call("Read", "path", "a")), says("A is done."), says("A and B are done.")); res.Content != "A and B are done." {
		t.Errorf("content %q", res.Content)
	}
}

func TestLoop_TimeLimitKeepsLedger(t *testing.T) {
	old := turnHardCap
	turnHardCap = 20 * time.Millisecond
	defer func() { turnHardCap = old }()
	b := newRunBench(t, 25)
	b.ctx = context.Background() // not controlled
	b.model.reply = func(int, *ai.GenerateRequest) (*ai.GenerateResponse, error) {
		time.Sleep(30 * time.Millisecond)
		return calls(call("Tasks")), nil
	}
	if res := b.do(calls(call("Tasks"))); len(res.Ledger) != 1 {
		t.Errorf("ledger %v", res.Ledger)
	}
}

func TestTasks_ComesWithBashOrEdit(t *testing.T) {
	for name, want := range map[string]bool{"Bash": true, "Edit": true, "Read": false} {
		r := NewRegistry(config.ToolsConfig{EnabledTools: []string{name}})
		if r.isToolEnabledLocked("Tasks") != want {
			t.Errorf("%s: Tasks enabled = %v", name, !want)
		}
	}
}

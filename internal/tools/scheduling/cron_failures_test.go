package scheduling

import (
	"context"
	"errors"
	"strings"
	"testing"

	"conduit/internal/tools/types"
)

type failingGateway struct {
	fullMockGatewayService
	list     []types.JobFailure
	resolved []string
}

func (g *failingGateway) JobFailures() []types.JobFailure { return g.list }
func (g *failingGateway) ResolveJobFailure(id, note string) error {
	if id != "f1" {
		return errors.New("there is no such failure")
	}
	g.resolved = append(g.resolved, id+":"+note)
	return nil
}

func TestCronToolFailures(t *testing.T) {
	g := &failingGateway{}
	tool := NewCronTool(&types.ToolServices{Gateway: g})
	do := func(args map[string]interface{}) *types.ToolResult {
		t.Helper()
		r, err := tool.Execute(context.Background(), args)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := do(map[string]interface{}{"action": "failures"}); !r.Success || !strings.HasPrefix(r.Content, "No failures") {
		t.Errorf("%+v", r)
	}
	g.list = []types.JobFailure{
		{ID: "f1", JobID: "a", JobName: "Job A", State: "open", Cause: "exit", Error: "exit status 1", Hint: "Run it by hand.", Count: 3, JobState: "changed"},
		{ID: "f2", JobID: "b", JobName: "Job B", State: "resolved", Error: "long ago"},
	}
	r := do(map[string]interface{}{"action": "failures"})
	for _, want := range []string{"1 failure(s)", "f1", "jobId a", "exit status 1", "Run it by hand.", "the job is changed", "3 time(s)"} {
		if !strings.Contains(r.Content, want) {
			t.Errorf("no %q in %s", want, r.Content)
		}
	}
	if strings.Contains(r.Content, "Job B") {
		t.Error("a resolved one is listed")
	}
	if r := do(map[string]interface{}{"action": "resolve_failure"}); r.Success {
		t.Error("resolved nothing in particular")
	}
	if r := do(map[string]interface{}{"action": "resolve_failure", "failureId": "f9"}); r.Success {
		t.Error("resolved what is not there")
	}
	if r := do(map[string]interface{}{"action": "resolve_failure", "failureId": "f1", "note": "new path"}); !r.Success || len(g.resolved) != 1 || g.resolved[0] != "f1:new path" {
		t.Errorf("%+v %v", r, g.resolved)
	}
	// A gateway without them says so.
	if r := do2(t, NewCronTool(&types.ToolServices{Gateway: &fullMockGatewayService{}})); r.Success {
		t.Errorf("%+v", r)
	}
}

func do2(t *testing.T, tool *CronTool) *types.ToolResult {
	t.Helper()
	r, err := tool.Execute(context.Background(), map[string]interface{}{"action": "failures"})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

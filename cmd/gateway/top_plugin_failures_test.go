package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"conduit/internal/plugins"
	"conduit/internal/top"
	"conduit/internal/topui"
)

func TestTopPluginFailures(t *testing.T) {
	var asked []top.FailureRequest
	fail := top.JobFailure{ID: "0a11b2c3", JobID: "job-a", Name: "Job A", State: top.FailureOpen, Rev: "r1", Error: "no", Count: 1}
	p := fakeTop(top.Snapshot{Failures: []top.JobFailure{fail}}, nil)
	p.failure = func(_ context.Context, r top.FailureRequest) (top.JobFailure, error) {
		f := fail
		f.Error = "no such file"
		if r.Action == top.FailureGet {
			return f, nil
		}
		asked = append(asked, r)
		if r.Rev != "" && r.Rev != f.Rev {
			return f, errors.New("this failure has changed")
		}
		return f, nil
	}
	args := func(more ...string) map[string]any {
		m := map[string]any{"failure": fail.ID, "rev": "r1"}
		for i := 0; i < len(more); i += 2 {
			m[more[i]] = more[i+1]
		}
		return m
	}
	for _, tool := range failureTools() {
		if r := pluginCall(t, p, tool.Name, "agent", args("state", "seen")); r.OK || len(asked) != 0 {
			t.Errorf("the agent called %s", tool.Name)
		}
	}
	for _, a := range []map[string]any{nil, args(), args("state", "burnt")} {
		if r := pluginCall(t, p, topui.MarkFailureTool, "tap", a); r.OK || len(asked) != 0 {
			t.Errorf("%v: %+v", a, r)
		}
	}
	for _, c := range []struct {
		tool, action string
		args         map[string]any
	}{
		{topui.RetryFailureTool, top.FailureRetry, args()},
		{topui.MarkFailureTool, top.FailureSeen, args("state", "seen")},
		{topui.MarkFailureTool, top.FailureResolved, args("state", "resolved", "note", "disk full")},
		{topui.MarkFailureTool, top.FailureNote, args("note", "")},
	} {
		r := pluginCall(t, p, c.tool, "tap", c.args)
		last := asked[len(asked)-1]
		if !r.OK || !slices.Contains(r.Changed, "failures") || last.Action != c.action || last.ID != fail.ID || last.Rev != "r1" {
			t.Errorf("%s: %+v, asked %+v", c.action, r, last)
		}
	}
	if r := pluginCall(t, p, topui.RetryFailureTool, "tap", args("rev", "r0")); r.OK {
		t.Error("an old picture was acted on")
	}
	out, err := p.run(context.Background(), []string{"view", topui.FailureView}, strings.NewReader(`{"args":{"failure":"0a11b2c3"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if v := out.(plugins.ViewResult); !v.OK || !strings.Contains(string(v.Root), "no such file") {
		t.Errorf("the sheet has not the whole error: %+v", v)
	}
}

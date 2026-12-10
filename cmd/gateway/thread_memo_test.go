package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/threads"
)

// The destructive thread commands refuse to run in the agent's shell.
func TestThreadCLI_RefusedInAgentShell(t *testing.T) {
	t.Setenv(config.ToolShellEnv, "1")
	for _, cmd := range []struct {
		name string
		run  func() error
	}{
		{"thread delete", func() error {
			c := threadDeleteCmd()
			c.SetArgs([]string{"t-x", "--yes", "--offline"})
			c.SetOut(&bytes.Buffer{})
			c.SetErr(&bytes.Buffer{})
			return c.Execute()
		}},
		{"thread memo delete", func() error {
			c := threadMemoDeleteCmd()
			c.SetArgs([]string{"memo-0123456789abcdef0123", "--yes", "--offline"})
			c.SetOut(&bytes.Buffer{})
			c.SetErr(&bytes.Buffer{})
			return c.Execute()
		}},
		{"thread retention accept-clock", func() error {
			c := threadRetentionAcceptClockCmd()
			c.SetArgs([]string{"--yes", "--offline"})
			c.SetOut(&bytes.Buffer{})
			c.SetErr(&bytes.Buffer{})
			return c.Execute()
		}},
	} {
		if err := cmd.run(); err == nil || !strings.Contains(err.Error(), "owner's step") {
			t.Fatalf("%s in the agent's shell: %v", cmd.name, err)
		}
	}
}

// memo list prints ids, state, kind and coverage; a member's need
// --private; show labels a summary as such.
func TestThreadMemoCLI(t *testing.T) {
	ctx := context.Background()
	ss, st := threadCLIDB(t)
	cliThread(t, ss, st, "owner", "t-own", "Owner plan", true)
	cliThread(t, ss, st, "m_ana", "t-ana", "CANARY-MEMBER-TITLE", true)
	own, _ := st.Get(ctx, "owner", "t-own")
	m, err := st.SaveMemo(ctx, own, threads.Coverage{}, threads.MemoResult{Summary: "Discussed: Acme.", Kind: threads.MemoKindSummary, Model: "model-a",
		ChunksRead: 3, CharsRead: 40000, TotalChars: 40000})
	if err != nil {
		t.Fatal(err)
	}
	ana, _ := st.Get(ctx, "m_ana", "t-ana")
	st.SaveMemo(ctx, ana, threads.Coverage{}, threads.MemoResult{Summary: "x", Kind: threads.MemoKindVerbatim})
	var out bytes.Buffer
	if err := memoList(ctx, &out, st, "owner", "", "", 10, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), m.ID) || !strings.Contains(out.String(), "full 40000/40000") ||
		strings.Contains(out.String(), "CANARY") {
		t.Fatalf("owner memo list:\n%s", out.String())
	}
	if _, err := memoPrincipal("m_ana", false); err == nil {
		t.Fatal("a member's memos without --private")
	}
	out.Reset()
	printMemo(&out, m)
	if !strings.Contains(out.String(), "Summary (written by a model") || !strings.Contains(out.String(), "Coverage: full") {
		t.Fatalf("show:\n%s", out.String())
	}
}

// The maintenance task only plans (with a reason and the earliest time
// per thread) in the agent's shell, without --offline, with --dry-run and
// while the gateway runs; with --offline and the gateway stopped it
// deletes a thread whose memo covers it once the grace the gateway
// recorded has passed (the CLI never advances the trusted clock).
func TestThreadRetentionTask(t *testing.T) {
	ctx := context.Background()
	ss, st := threadCLIDB(t)
	key := cliThread(t, ss, st, "owner", "t-old", "Old", true)
	ss.AddMessage(key, "user", "hello Acme", nil)
	if _, err := ss.DB().Exec(`UPDATE threads SET archived_at = ? WHERE id = 't-old'`,
		time.Now().Add(-91*24*time.Hour).UTC().Format(threads.StoredTimeLayout)); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	// What the gateway recorded: trusted time, deletion enabled long ago,
	// the thread first seen due a day ago.
	st.ApplyDeletionMode(ctx, threads.DeletionOff, now.Add(-30*24*time.Hour))
	st.ApplyDeletionMode(ctx, threads.DeletionOn, now.Add(-15*24*time.Hour))
	if err := st.AcceptClock(ctx, now); err != nil {
		t.Fatal(err)
	}
	th, _ := st.Get(ctx, "owner", "t-old")
	if _, err := st.ObserveDue(ctx, th, 90, now.Add(-25*time.Hour)); err != nil {
		t.Fatal(err)
	}
	task := &threadRetentionTask{db: ss.DB(), policy: threads.RetentionPolicy{DefaultDays: 90}, wall: func() time.Time { return now },
		mode: threads.DeletionOn, offline: true, agent: func() string { return "CONDUIT_TOOL_SHELL is set" }}
	res := task.Execute(ctx)
	rep := res.Details.(*ThreadRetentionReport)
	if !res.Success || !rep.DryRun || !strings.Contains(rep.Note, "owner's step") || len(rep.Items) != 1 {
		t.Fatalf("agent shell: %+v", rep)
	}
	task.agent = nil
	task.offline = false
	if rep := task.Execute(ctx).Details.(*ThreadRetentionReport); !rep.DryRun || !strings.Contains(rep.Note, "--offline") {
		t.Fatalf("without --offline: %+v", rep)
	}
	task.offline = true
	task.running = func() bool { return true }
	if rep := task.Execute(ctx).Details.(*ThreadRetentionReport); !rep.DryRun {
		t.Fatalf("gateway running: %+v", rep)
	}
	if _, err := st.Get(ctx, "owner", "t-old"); err != nil {
		t.Fatal("deleted by a planning run")
	}
	task.running = func() bool { return false }
	var events []string
	task.audit = func(ev map[string]any) error { events = append(events, ev["event"].(string)); return nil }
	res = task.Execute(ctx)
	if rep := res.Details.(*ThreadRetentionReport); rep.Deleted != 1 {
		t.Fatalf("real run: %+v (%s)", rep, res.Message)
	}
	if strings.Join(events, ",") != "memo_written,thread_deleted" {
		t.Fatalf("audit = %v", events)
	}
	var out bytes.Buffer
	printThreadRetention(&out, res.Details.(*ThreadRetentionReport))
	if !strings.Contains(out.String(), "owner/t-old: deleted") {
		t.Fatalf("report:\n%s", out.String())
	}
}
